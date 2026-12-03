// Package main implements pipolinkcheck, a command-line link checker that
// crawls a site, validates its hyperlinks and assets, and reports broken links
// to a CSV file.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/pelletier/go-toml/v2"
)

// Defaults and bounds used to configure a crawl.
const (
	appPrefix        = "pipolinkcheck"
	defaultBaseURL   = "https://example.com/"
	defaultUserAgent = "Mozilla/5.0 (compatible; PipoLinkCheckBot/1.0)"
	// Large sites (e.g. enterprise intranets) easily exceed a few hundred
	// thousand URLs, so the cap and queues are sized well beyond that while
	// still bounding memory use.
	defaultMaxLinks = 1_000_000

	linkQueueSize    = 50_000
	resultsQueueSize = 1_000
	flushInterval    = 500 * time.Millisecond
	csvSeparator     = ';'
	summaryExtension = ".summary.csv"

	minWorkers        = 2
	maxWorkers        = 16
	inFlightPerWorker = 4

	defaultRenderTabs = 4
	maxRenderTabs     = 16

	minReqsPerSecond = 2
	maxReqsPerSecond = 20
)

var errInvalidBaseURL = errors.New("invalid base URL")

// tagMap maps link-bearing HTML tags to the attributes holding their URL and
// optional display name.
var tagMap = map[string]struct {
	urlAttr  string
	nameAttr string
}{
	"a":      {urlAttr: "href", nameAttr: "title"},
	"img":    {urlAttr: "src", nameAttr: "alt"},
	"link":   {urlAttr: "href", nameAttr: "title"},
	"script": {urlAttr: "src", nameAttr: "title"},
	"video":  {urlAttr: "src", nameAttr: "title"},
	"source": {urlAttr: "src", nameAttr: "title"},
}

// Config holds all user-configurable settings for the crawl.
type Config struct {
	BaseURL       string // starting URL of the crawl.
	AllowedURLs   string // comma-separated list of allowed URL prefixes.
	ExcludedURLs  string // comma-separated list of excluded URL prefixes.
	UserAgent     string // sent with every HTTP request.
	MaxReqs       int    // maximum requests per second.
	Workers       int    // number of parallel workers (0 for auto-compute).
	MaxLinks      int    // bounds the number of unique links crawled.
	OutputFile    string // path of the output CSV file.
	SummaryFile   string // path of the summary CSV file.
	GroupSelector string // CSS selector whose text supplies a page's group value.
	GroupRegex    string // case-insensitive regex extracting the group value from the selected text.
	Soft404URL    string // redirect destination that identifies a soft 404.
	Verbose       bool   // enables detailed logging output.
	LogAll        bool   // logs every visited link in the CSV result, not only broken ones.
	LogExcluded   bool   // logs explicitly excluded URLs in the CSV result.
	InsecureTLS   bool   // skips TLS certificate verification.
	NoExternal    bool   // skips checking links outside the allowed prefixes.
	RenderTabs    int    // number of Chrome tabs rendering pages concurrently.
	ChromeProfile string // Chrome user data directory (persistent login).
	Headed        bool   // show Chrome window (for manual login).
	Login         bool   // open Chrome for manual login, then exit.

	allowedURL   []url.URL      // parsed allowed URL prefixes.
	excludedURL  []url.URL      // parsed excluded URL prefixes.
	groupMatcher *regexp.Regexp // compiled, case-insensitive group regex.
	soft404URL   *url.URL       // resolved soft-404 destination, when configured.
}

// NewConfig parses command-line flags and returns a populated Config.
// The optional -config flag names a TOML file whose keys mirror the flag
// names; its values act as defaults, and command-line flags still override
// them. NewConfigWithOptions applies the validation and the derived defaults.
func NewConfig() (*Config, error) {
	cfg := defaultConfig()

	// Extract only -config, so the file's values can become the flag
	// defaults before the full flag set is parsed.
	configFile := findFlagValue(os.Args[1:], "config")
	if configFile != "" {
		if err := applyConfigFile(cfg, configFile); err != nil {
			return nil, err
		}
	}

	fs := newFlagSet(cfg)
	if err := fs.Parse(os.Args[1:]); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}

	return NewConfigWithOptions(cfg)
}

// defaultConfig returns a Config holding the built-in flag defaults, so a
// -config file or command-line flags only override what they set.
func defaultConfig() *Config {
	return &Config{
		BaseURL:       defaultBaseURL,
		MaxReqs:       maxReqsPerSecond,
		MaxLinks:      defaultMaxLinks,
		UserAgent:     defaultUserAgent,
		Verbose:       true,
		RenderTabs:    defaultRenderTabs,
		ChromeProfile: "",
	}
}

// tomlStringList converts a TOML value — a single string or an array of
// strings — into the comma-separated form the corresponding command-line flag
// uses.
func tomlStringList(value any) (string, error) {
	switch v := value.(type) {
	case string:
		return v, nil
	case []any:
		items := make([]string, 0, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return "", fmt.Errorf("item %d is not a string", i)
			}
			items = append(items, s)
		}
		return strings.Join(items, ","), nil
	default:
		return "", errors.New("expected a string or an array of strings")
	}
}

// applyConfigFile reads a TOML configuration file and copies its values into
// cfg. Keys mirror the command-line flag names and unknown keys are rejected.
// Only keys present in the file are applied, so flag defaults stay effective
// for everything else. allowed and excluded accept either a single
// comma-separated string or an array of prefixes.
func applyConfigFile(cfg *Config, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading config file: %w", err)
	}

	var all map[string]any
	if err := toml.Unmarshal(data, &all); err != nil {
		return fmt.Errorf("parsing config file %s: %w", path, err)
	}

	// allowed and excluded are handled separately because they may be arrays;
	// remove them so the strict struct decode below does not reject them.
	var allowed, excluded any
	if v, ok := all["allowed"]; ok {
		allowed = v
		delete(all, "allowed")
	}
	if v, ok := all["excluded"]; ok {
		excluded = v
		delete(all, "excluded")
	}

	if allowed != nil {
		if cfg.AllowedURLs, err = tomlStringList(allowed); err != nil {
			return fmt.Errorf("parsing config file %s: allowed: %w", path, err)
		}
	}
	if excluded != nil {
		if cfg.ExcludedURLs, err = tomlStringList(excluded); err != nil {
			return fmt.Errorf("parsing config file %s: excluded: %w", path, err)
		}
	}

	rest, err := toml.Marshal(all)
	if err != nil {
		return fmt.Errorf("parsing config file %s: %w", path, err)
	}

	var file struct {
		BaseURL       *string `toml:"base"`
		MaxReqs       *int    `toml:"maxreqs"`
		Workers       *int    `toml:"workers"`
		MaxLinks      *int    `toml:"maxlinks"`
		OutputFile    *string `toml:"output"`
		UserAgent     *string `toml:"user-agent"`
		Verbose       *bool   `toml:"verbose"`
		LogAll        *bool   `toml:"log-all"`
		LogExcluded   *bool   `toml:"log-excluded"`
		InsecureTLS   *bool   `toml:"insecure-tls"`
		NoExternal    *bool   `toml:"no-external"`
		RenderTabs    *int    `toml:"render-tabs"`
		ChromeProfile *string `toml:"chrome-profile"`
		GroupSelector *string `toml:"group-selector"`
		GroupRegex    *string `toml:"group-regex"`
		Soft404URL    *string `toml:"soft-404-url"`
		Headed        *bool   `toml:"headed"`
		Login         *bool   `toml:"login"`
	}
	dec := toml.NewDecoder(bytes.NewReader(rest))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return fmt.Errorf("parsing config file %s: %w", path, err)
	}

	if file.BaseURL != nil {
		cfg.BaseURL = *file.BaseURL
	}
	if file.MaxReqs != nil {
		cfg.MaxReqs = *file.MaxReqs
	}
	if file.Workers != nil {
		cfg.Workers = *file.Workers
	}
	if file.MaxLinks != nil {
		cfg.MaxLinks = *file.MaxLinks
	}
	if file.OutputFile != nil {
		cfg.OutputFile = *file.OutputFile
	}
	if file.UserAgent != nil {
		cfg.UserAgent = *file.UserAgent
	}
	if file.Verbose != nil {
		cfg.Verbose = *file.Verbose
	}
	if file.LogAll != nil {
		cfg.LogAll = *file.LogAll
	}
	if file.LogExcluded != nil {
		cfg.LogExcluded = *file.LogExcluded
	}
	if file.InsecureTLS != nil {
		cfg.InsecureTLS = *file.InsecureTLS
	}
	if file.NoExternal != nil {
		cfg.NoExternal = *file.NoExternal
	}
	if file.RenderTabs != nil {
		cfg.RenderTabs = *file.RenderTabs
	}
	if file.ChromeProfile != nil {
		cfg.ChromeProfile = *file.ChromeProfile
	}
	if file.GroupSelector != nil {
		cfg.GroupSelector = *file.GroupSelector
	}
	if file.GroupRegex != nil {
		cfg.GroupRegex = *file.GroupRegex
	}
	if file.Soft404URL != nil {
		cfg.Soft404URL = *file.Soft404URL
	}
	if file.Headed != nil {
		cfg.Headed = *file.Headed
	}
	if file.Login != nil {
		cfg.Login = *file.Login
	}
	return nil
}

// newFlagSet registers the command-line flags on a local FlagSet, leaving the
// process-global flag.CommandLine untouched so tests can parse independently.
// The current values of cfg serve as the flag defaults, so values loaded from
// a -config file remain in effect unless overridden on the command line.
func newFlagSet(cfg *Config) *flag.FlagSet {
	fs := flag.NewFlagSet(appPrefix, flag.ContinueOnError)
	// NewConfig surfaces parse errors to main, which prints them together with
	// the usage text; suppressing the FlagSet's own output avoids duplicating it.
	fs.SetOutput(io.Discard)
	fs.Usage = func() {
		out := fs.Output()
		_, _ = fmt.Fprintf(out, "Usage: %s [options]\n\n", os.Args[0])
		_, _ = fmt.Fprintf(out, "Version: %s\n\n", Version)
		_, _ = fmt.Fprintln(out, "Options:")
		fs.PrintDefaults()
	}

	fs.StringVar(&cfg.BaseURL, "base", cfg.BaseURL, "Base URL to start crawling from")
	fs.StringVar(&cfg.AllowedURLs, "allowed", cfg.AllowedURLs, "Comma-separated list of allowed URL prefixes")
	fs.StringVar(&cfg.ExcludedURLs, "excluded", cfg.ExcludedURLs, "Comma-separated list of excluded URL prefixes")
	fs.IntVar(&cfg.MaxReqs, "maxreqs", cfg.MaxReqs, "Maximum requests per second")
	fs.IntVar(&cfg.Workers, "workers", cfg.Workers, "Number of parallel workers (0 for auto-compute based on CPUs)")
	fs.IntVar(&cfg.MaxLinks, "maxlinks", cfg.MaxLinks, "Maximum number of unique links to crawl (0 for default)")
	fs.StringVar(&cfg.OutputFile, "output", cfg.OutputFile, "Output CSV file path")
	fs.StringVar(&cfg.UserAgent, "user-agent", cfg.UserAgent, "User-Agent header sent with every request")
	fs.BoolVar(&cfg.Verbose, "verbose", cfg.Verbose, "detailed logging output for debugging and monitoring purposes")
	fs.BoolVar(&cfg.LogAll, "log-all", cfg.LogAll, "log every visited link in the CSV result, not only broken ones")
	fs.BoolVar(&cfg.LogExcluded, "log-excluded", cfg.LogExcluded, "log explicitly excluded URLs in the CSV result")
	fs.BoolVar(&cfg.InsecureTLS, "insecure-tls", cfg.InsecureTLS, "skips TLS certificate verification (not recommended)")
	fs.BoolVar(&cfg.NoExternal, "no-external", cfg.NoExternal, "skips checking links outside the allowed prefixes")
	fs.IntVar(&cfg.RenderTabs, "render-tabs", cfg.RenderTabs, fmt.Sprintf("Number of Chrome tabs used concurrently (0 for default %d)", defaultRenderTabs))
	fs.StringVar(&cfg.ChromeProfile, "chrome-profile", cfg.ChromeProfile, "Chrome user data directory for persistent cookies/login")
	fs.StringVar(&cfg.GroupSelector, "group-selector", cfg.GroupSelector, "CSS selector whose text supplies the group value for a page")
	fs.StringVar(&cfg.GroupRegex, "group-regex", cfg.GroupRegex, "case-insensitive regex extracting the group value from the selector's text (first capture group, or the whole match)")
	fs.StringVar(&cfg.Soft404URL, "soft-404-url", cfg.Soft404URL, "redirect destination to report as a broken link (absolute URL or path relative to base)")
	fs.BoolVar(&cfg.Headed, "headed", cfg.Headed, "show Chrome window (use for manual SAML/login)")
	fs.BoolVar(&cfg.Login, "login", cfg.Login, "open Chrome to the base URL for manual login, then exit")
	// Accepted and documented here, but already applied by the -config
	// lookup in NewConfig; re-registering it keeps it in the usage text.
	var ignored string
	fs.StringVar(&ignored, "config", "", "TOML configuration file supplying default values for the options (command-line flags take precedence)")
	return fs
}

// findFlagValue returns the value of the named boolean-taking flag in args,
// supporting both "-name value" and "-name=value" forms, or "" when absent.
func findFlagValue(args []string, name string) string {
	for i, arg := range args {
		if arg == "-"+name || arg == "--"+name {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		if value, ok := strings.CutPrefix(arg, "-"+name+"="); ok {
			return value
		}
		if value, ok := strings.CutPrefix(arg, "--"+name+"="); ok {
			return value
		}
	}
	return ""
}

// printUsage prints flag help to standard error.
func printUsage() {
	fs := newFlagSet(defaultConfig())
	fs.SetOutput(os.Stderr)
	fs.Usage()
}

// NewConfigWithOptions validates cfg, applies defaults, stores the parsed
// scope prefixes, and returns cfg for embedding in another Go program.
func NewConfigWithOptions(cfg *Config) (*Config, error) {
	baseURL, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidBaseURL, err)
	}
	if baseURL.Scheme != "http" && baseURL.Scheme != "https" {
		return nil, fmt.Errorf("%w: scheme must be http or https", errInvalidBaseURL)
	}
	if baseURL.Host == "" {
		return nil, fmt.Errorf("%w: missing host", errInvalidBaseURL)
	}

	var soft404URL *url.URL
	if cfg.Soft404URL != "" {
		soft404URL, err = url.Parse(cfg.Soft404URL)
		if err != nil {
			return nil, fmt.Errorf("invalid soft-404-url: %w", err)
		}
		soft404URL = baseURL.ResolveReference(soft404URL)
		if (soft404URL.Scheme != "http" && soft404URL.Scheme != "https") || soft404URL.Host == "" || soft404URL.Fragment != "" {
			return nil, fmt.Errorf("invalid soft-404-url: expected an HTTP(S) URL without a fragment")
		}
	}

	if (cfg.GroupSelector == "") != (cfg.GroupRegex == "") {
		return nil, fmt.Errorf("group-selector and group-regex must be provided together")
	}
	var groupMatcher *regexp.Regexp
	if cfg.GroupRegex != "" {
		groupMatcher, err = regexp.Compile("(?i)" + cfg.GroupRegex)
		if err != nil {
			return nil, fmt.Errorf("invalid group regex: %w", err)
		}
	}

	allowedURL, err := parseURLList(cfg.AllowedURLs, cfg.BaseURL, baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid allowed URL: %w", err)
	}

	excludedURL, err := parseURLList(cfg.ExcludedURLs, "", baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid excluded URL: %w", err)
	}

	cfg.allowedURL = allowedURL
	cfg.excludedURL = excludedURL
	cfg.MaxReqs = clampReqsPerSecond(cfg.MaxReqs)

	n := runtime.NumCPU() - 1
	if cfg.Workers > 0 {
		n = cfg.Workers
	}
	cfg.Workers = max(minWorkers, min(maxWorkers, n))

	if cfg.RenderTabs <= 0 {
		cfg.RenderTabs = defaultRenderTabs
	}
	cfg.RenderTabs = min(maxRenderTabs, cfg.RenderTabs)

	if cfg.MaxLinks <= 0 {
		cfg.MaxLinks = defaultMaxLinks
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = defaultUserAgent
	}
	if cfg.OutputFile == "" {
		cfg.OutputFile = defaultOutputFileFromURL(cfg.BaseURL)
	}
	cfg.groupMatcher = groupMatcher
	cfg.soft404URL = soft404URL
	cfg.SummaryFile = summaryPathForOutput(cfg.OutputFile)
	if cfg.ChromeProfile == "" {
		cfg.ChromeProfile = defaultChromeProfileDir()
	}
	return cfg, nil
}

// defaultChromeProfileDir returns the user's existing Chrome/Chromium profile
// directory when it exists, so persisted SAML/SSO sessions can be reused.
// Falls back to a dedicated profile dir when no system browser profile is found.
func defaultChromeProfileDir() string {
	home, _ := os.UserHomeDir()

	candidates := []string{}
	switch runtime.GOOS {
	case "linux":
		candidates = append(
			candidates,
			filepath.Join(home, ".config", "google-chrome"),
			filepath.Join(home, ".config", "chromium"),
			filepath.Join(home, ".config", "google-chrome-stable"),
		)
	case "darwin":
		candidates = append(
			candidates,
			filepath.Join(home, "Library", "Application Support", "Google", "Chrome"),
			filepath.Join(home, "Library", "Application Support", "Chromium"),
		)
	case "windows":
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			candidates = append(
				candidates,
				filepath.Join(local, "Google", "Chrome", "User Data"),
				filepath.Join(local, "Chromium", "User Data"),
			)
		}
	}

	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && info.IsDir() {
			return c
		}
	}

	if home != "" {
		return filepath.Join(home, ".config", "pipolinkcheck", "chrome-profile")
	}
	return "pipolinkcheck-chrome-profile"
}

// parseURLList parses a comma-separated list of URL prefixes, falling back to
// def when rawList is empty. It parses and validates each entry up front so the
// crawl never reparses them, and normalises hosts to lowercase so look-alike
// casing can never leak into the stored scopes. Entries that are relative to
// the base (e.g. "/test") are resolved against baseURL so they become absolute
// prefixes. Surrounding whitespace and empty entries (e.g. from a trailing
// comma) are ignored.
func parseURLList(rawList, def string, baseURL *url.URL) ([]url.URL, error) {
	rawList = strings.TrimSpace(rawList)
	if rawList == "" {
		rawList = def
	}
	if rawList == "" {
		return nil, nil
	}

	list := make([]url.URL, 0, 4)
	for item := range strings.SplitSeq(rawList, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}

		u, err := url.Parse(item)
		if err != nil {
			return nil, err
		}
		if u.Scheme == "" && baseURL != nil {
			u = baseURL.ResolveReference(u)
		}
		u.Host = strings.ToLower(u.Host)
		list = append(list, *u)
	}

	return list, nil
}

// defaultOutputFileFromURL generates a default CSV filename from a URL.
// It strips the scheme and replaces characters unsafe for filenames with '_'.
func defaultOutputFileFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}

	base := u.Host + u.Path

	base = strings.TrimRight(base, "/")
	base = sanitizeFilename(base)

	return appPrefix + "-" + base + ".csv"
}

// summaryPathForOutput returns a summary CSV path for the given output file by
// replacing its extension with ".summary.csv" (e.g. "out.csv" ->
// "out.summary.csv", "out.txt" -> "out.summary.csv", "out" -> "out.summary.csv").
func summaryPathForOutput(outputFile string) string {
	return strings.TrimSuffix(outputFile, filepath.Ext(outputFile)) + summaryExtension
}

// sanitizeFilename replaces any character that isn't alphanumeric, dash, dot, or underscore with '-'.
func sanitizeFilename(s string) string {
	var safe strings.Builder
	safe.Grow(len(s))

	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '.' && r != '_' && r != '-' {
			r = '-'
		}
		safe.WriteRune(r)
	}

	return safe.String()
}
