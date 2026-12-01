// Package main implements pipolinkcheck, a command-line link checker that
// crawls a site, validates its hyperlinks and assets, and reports broken links
// to a CSV file.
package main

import (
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
	Verbose       bool   // enables detailed logging output.
	LogAll        bool   // logs every visited link in the CSV result, not only broken ones.
	InsecureTLS   bool   // skips TLS certificate verification.
	NoExternal    bool   // skips checking links outside the allowed prefixes.
	RenderTabs    int    // number of Chrome tabs rendering pages concurrently.
	ChromeProfile string // Chrome user data directory (persistent login).
	Headed        bool   // show Chrome window (for manual login).
	Login         bool   // open Chrome for manual login, then exit.

	allowedURL   []url.URL      // parsed allowed URL prefixes.
	excludedURL  []url.URL      // parsed excluded URL prefixes.
	groupMatcher *regexp.Regexp // compiled, case-insensitive group regex.
}

// NewConfig parses command-line flags and returns a populated Config.
func NewConfig() (*Config, error) {
	cfg := &Config{}
	fs := newFlagSet(cfg)
	if err := fs.Parse(os.Args[1:]); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}

	return NewConfigWithOptions(cfg)
}

// newFlagSet registers the command-line flags on a local FlagSet, leaving the
// process-global flag.CommandLine untouched so tests can parse independently.
func newFlagSet(cfg *Config) *flag.FlagSet {
	fs := flag.NewFlagSet(appPrefix, flag.ContinueOnError)
	// NewConfig surfaces parse errors to main, which prints them together with
	// the usage text; suppressing the FlagSet's own output avoids duplicating it.
	fs.SetOutput(io.Discard)
	fs.Usage = func() {
		out := fs.Output()
		fmt.Fprintf(out, "Usage: %s [options]\n\n", os.Args[0])
		fmt.Fprintf(out, "Version: %s\n\n", Version)
		fmt.Fprintln(out, "Options:")
		fs.PrintDefaults()
	}

	fs.StringVar(&cfg.BaseURL, "base", defaultBaseURL, "Base URL to start crawling from")
	fs.StringVar(&cfg.AllowedURLs, "allowed", "", "Comma-separated list of allowed URL prefixes")
	fs.StringVar(&cfg.ExcludedURLs, "excluded", "", "Comma-separated list of excluded URL prefixes")
	fs.IntVar(&cfg.MaxReqs, "maxreqs", maxReqsPerSecond, "Maximum requests per second")
	fs.IntVar(&cfg.Workers, "workers", 0, "Number of parallel workers (0 for auto-compute based on CPUs)")
	fs.IntVar(&cfg.MaxLinks, "maxlinks", defaultMaxLinks, "Maximum number of unique links to crawl (0 for default)")
	fs.StringVar(&cfg.OutputFile, "output", "", "Output CSV file path")
	fs.StringVar(&cfg.UserAgent, "user-agent", defaultUserAgent, "User-Agent header sent with every request")
	fs.BoolVar(&cfg.Verbose, "verbose", true, "detailed logging output for debugging and monitoring purposes")
	fs.BoolVar(&cfg.LogAll, "log-all", false, "log every visited link in the CSV result, not only broken ones")
	fs.BoolVar(&cfg.InsecureTLS, "insecure-tls", false, "skips TLS certificate verification (not recommended)")
	fs.BoolVar(&cfg.NoExternal, "no-external", false, "skips checking links outside the allowed prefixes")
	fs.IntVar(&cfg.RenderTabs, "render-tabs", defaultRenderTabs, fmt.Sprintf("Number of Chrome tabs used concurrently (0 for default %d)", defaultRenderTabs))
	fs.StringVar(&cfg.ChromeProfile, "chrome-profile", "", "Chrome user data directory for persistent cookies/login")
	fs.StringVar(&cfg.GroupSelector, "group-selector", "", "CSS selector whose text supplies the group value for a page")
	fs.StringVar(&cfg.GroupRegex, "group-regex", "", "case-insensitive regex extracting the group value from the selector's text (first capture group, or the whole match)")
	fs.BoolVar(&cfg.Headed, "headed", false, "show Chrome window (use for manual SAML/login)")
	fs.BoolVar(&cfg.Login, "login", false, "open Chrome to the base URL for manual login, then exit")
	return fs
}

// printUsage prints flag help to standard error.
func printUsage() {
	fs := newFlagSet(&Config{})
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
	if i := strings.LastIndexByte(outputFile, '.'); i != -1 {
		return outputFile[:i] + summaryExtension
	}

	return outputFile + summaryExtension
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
