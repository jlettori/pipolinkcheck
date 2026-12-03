package main

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func configTestFile(t *testing.T) string {
	t.Helper()
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	return filepath.Join("testdata", name+".toml")
}

func TestSoft404Configuration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("soft-404-url = '/missing'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	if err := applyConfigFile(cfg, path); err != nil {
		t.Fatal(err)
	}
	if cfg.Soft404URL != "/missing" {
		t.Fatalf("TOML soft-404-url = %q", cfg.Soft404URL)
	}
	if err := newFlagSet(cfg).Parse([]string{"-soft-404-url", "/error?code=404"}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewConfigWithOptions(cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.soft404URL.String(); got != "https://example.com/error?code=404" {
		t.Fatalf("resolved soft-404-url = %q", got)
	}
	for _, value := range []string{"http://[", "ftp://example.com/error", "/error#fragment"} {
		cfg.Soft404URL = value
		if _, err := NewConfigWithOptions(cfg); err == nil {
			t.Errorf("accepted invalid soft-404-url %q", value)
		}
	}
}

func TestNewConfigDefaults(t *testing.T) {
	saveArgs := os.Args
	defer func() { os.Args = saveArgs }()

	os.Args = []string{"linkcheck", "-config", configTestFile(t)}

	cfg, err := NewConfig()
	if err != nil {
		t.Fatalf("NewConfig() unexpected error: %v", err)
	}

	if cfg.BaseURL != defaultBaseURL {
		t.Errorf("BaseURL = %q; want %q", cfg.BaseURL, defaultBaseURL)
	}
	if len(cfg.allowedURL) != 1 || cfg.allowedURL[0].String() != defaultBaseURL {
		t.Errorf("AllowedPrefix = %v; want [%q]", cfg.allowedURL, defaultBaseURL)
	}
	if cfg.MaxReqs != maxReqsPerSecond {
		t.Errorf("RateLimit = %d; want %d", cfg.MaxReqs, maxReqsPerSecond)
	}
	wantWorkers := max(minWorkers, min(maxWorkers, runtime.NumCPU()-1))
	if cfg.Workers != wantWorkers {
		t.Errorf("Workers = %d; want %d", cfg.Workers, wantWorkers)
	}
	if cfg.RenderTabs != defaultRenderTabs {
		t.Errorf("RenderTabs = %d; want %d", cfg.RenderTabs, defaultRenderTabs)
	}
	if cfg.UserAgent != defaultUserAgent {
		t.Errorf("UserAgent = %q; want %q", cfg.UserAgent, defaultUserAgent)
	}
	if cfg.LogAll {
		t.Error("LogAll = true; want false by default")
	}
	wantOutput := appPrefix + "-example.com.csv"
	if cfg.OutputFile != wantOutput {
		t.Errorf("OutputFile = %q; want %q", cfg.OutputFile, wantOutput)
	}
}

func TestNewConfigCustom(t *testing.T) {
	saveArgs := os.Args
	defer func() { os.Args = saveArgs }()

	os.Args = []string{
		"linkcheck",
		"-config", configTestFile(t),
		"-base", "https://example.com",
		"-allowed", "https://example.com,https://sub.example.com",
		"-maxreqs", "20",
		"-user-agent", "MyBot/1.0",
		"-output", "/tmp/results.csv",
	}

	cfg, err := NewConfig()
	if err != nil {
		t.Fatalf("NewConfig() unexpected error: %v", err)
	}

	if cfg.BaseURL != "https://example.com" {
		t.Errorf("BaseURL = %q; want %q", cfg.BaseURL, "https://example.com")
	}
	wantAllowed := []string{"https://example.com", "https://sub.example.com"}
	if len(cfg.allowedURL) != len(wantAllowed) {
		t.Errorf("AllowedPrefix length = %d; want %d", len(cfg.allowedURL), len(wantAllowed))
	}
	for i := range wantAllowed {
		if cfg.allowedURL[i].String() != wantAllowed[i] {
			t.Errorf("AllowedPrefix[%d] = %q; want %q", i, cfg.allowedURL[i].String(), wantAllowed[i])
		}
	}
	if cfg.MaxReqs != 20 {
		t.Errorf("RateLimit = %d; want 20", cfg.MaxReqs)
	}
	wantWorkers := max(minWorkers, min(maxWorkers, runtime.NumCPU()-1))
	if cfg.Workers != wantWorkers {
		t.Errorf("Workers = %d; want %d", cfg.Workers, wantWorkers)
	}
	if cfg.UserAgent != "MyBot/1.0" {
		t.Errorf("UserAgent = %q; want %q", cfg.UserAgent, "MyBot/1.0")
	}
	if cfg.OutputFile != "/tmp/results.csv" {
		t.Errorf("OutputFile = %q; want %q", cfg.OutputFile, "/tmp/results.csv")
	}
}

func TestNewConfigLogAll(t *testing.T) {
	saveArgs := os.Args
	defer func() { os.Args = saveArgs }()

	os.Args = []string{"linkcheck", "-config", configTestFile(t), "-log-all"}

	cfg, err := NewConfig()
	if err != nil {
		t.Fatalf("NewConfig() unexpected error: %v", err)
	}
	if !cfg.LogAll {
		t.Error("LogAll = false; want true after -log-all")
	}
}

func TestLogExcludedConfiguration(t *testing.T) {
	cfg := defaultConfig()
	if cfg.LogExcluded {
		t.Fatal("LogExcluded should be disabled by default")
	}
	if err := applyConfigFile(cfg, configTestFile(t)); err != nil {
		t.Fatal(err)
	}
	if !cfg.LogExcluded {
		t.Fatal("TOML did not enable LogExcluded")
	}
	if err := newFlagSet(cfg).Parse([]string{"-log-excluded=false"}); err != nil {
		t.Fatal(err)
	}
	if cfg.LogExcluded {
		t.Fatal("flag did not override TOML")
	}
	if err := newFlagSet(cfg).Parse([]string{"-log-excluded"}); err != nil || !cfg.LogExcluded {
		t.Fatalf("flag did not enable LogExcluded: %v", err)
	}
}

func TestNewConfigAllowedDefaultIsRoot(t *testing.T) {
	saveArgs := os.Args
	defer func() { os.Args = saveArgs }()

	os.Args = []string{"linkcheck", "-config", configTestFile(t), "-base", "https://custom-base.com"}

	cfg, err := NewConfig()
	if err != nil {
		t.Fatalf("NewConfig() unexpected error: %v", err)
	}

	if cfg.BaseURL != "https://custom-base.com" {
		t.Errorf("BaseURL = %q; want %q", cfg.BaseURL, "https://custom-base.com")
	}
	if len(cfg.allowedURL) != 1 || cfg.allowedURL[0].String() != "https://custom-base.com" {
		t.Errorf("AllowedPrefix = %v; want [%q]", cfg.allowedURL, "https://custom-base.com")
	}
}

func TestNewConfigUnexpectedArgs(t *testing.T) {
	saveArgs := os.Args
	defer func() { os.Args = saveArgs }()

	os.Args = []string{"linkcheck", "-config", configTestFile(t), "extra-arg"}

	_, err := NewConfig()
	if err == nil {
		t.Fatal("NewConfig() expected error for unexpected arguments, got nil")
	}
}

func TestNewConfigFlagParseError(t *testing.T) {
	saveArgs := os.Args
	defer func() { os.Args = saveArgs }()

	os.Args = []string{"linkcheck", "-config", configTestFile(t), "-unknown-flag"}

	_, err := NewConfig()
	if err == nil {
		t.Fatal("NewConfig() expected error for unknown flag, got nil")
	}
}

func TestNewConfigWithOptionsInvalidExcludedURL(t *testing.T) {
	opts := &Config{
		BaseURL:      "https://example.com",
		ExcludedURLs: "://invalid",
	}
	_, err := NewConfigWithOptions(opts)
	if err == nil {
		t.Fatal("expected error for invalid excluded URL, got nil")
	}
}

func TestNewConfigWithOptionsEmptyUserAgentDefaults(t *testing.T) {
	opts := &Config{
		BaseURL: "https://example.com",
	}
	cfg, err := NewConfigWithOptions(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.UserAgent != defaultUserAgent {
		t.Errorf("userAgent = %q; want %q", cfg.UserAgent, defaultUserAgent)
	}
}

func TestNewConfigWithOptionsEmptyOutputFileDefaults(t *testing.T) {
	opts := &Config{
		BaseURL: "https://example.com",
	}
	cfg, err := NewConfigWithOptions(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantOutput := appPrefix + "-example.com.csv"
	if cfg.OutputFile != wantOutput {
		t.Errorf("outputFile = %q; want %q", cfg.OutputFile, wantOutput)
	}
}

func TestNewConfigWithOptionsMaxReqsZero(t *testing.T) {
	opts := &Config{
		BaseURL: "https://example.com",
		MaxReqs: 0,
	}
	cfg, err := NewConfigWithOptions(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.MaxReqs != minReqsPerSecond {
		t.Errorf("maxReqs = %d; want %d", cfg.MaxReqs, minReqsPerSecond)
	}
}

func TestNewConfigWithOptionsExcludedURL(t *testing.T) {
	opts := &Config{
		BaseURL:      "https://example.com",
		ExcludedURLs: "https://example.com/excluded",
	}
	cfg, err := NewConfigWithOptions(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.excludedURL) != 1 || cfg.excludedURL[0].String() != "https://example.com/excluded" {
		t.Errorf("excludedURL = %v; want [%q]", cfg.excludedURL, "https://example.com/excluded")
	}
}

func TestNewConfigWithOptionsRelativeURLsResolvedToRoot(t *testing.T) {
	opts := &Config{
		BaseURL:      "https://example.com/",
		AllowedURLs:  "/test,/api",
		ExcludedURLs: "/private",
	}
	cfg, err := NewConfigWithOptions(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantAllowed := []string{"https://example.com/test", "https://example.com/api"}
	if len(cfg.allowedURL) != len(wantAllowed) {
		t.Fatalf("allowedURL length = %d; want %d", len(cfg.allowedURL), len(wantAllowed))
	}
	for i := range wantAllowed {
		if cfg.allowedURL[i].String() != wantAllowed[i] {
			t.Errorf("allowedURL[%d] = %q; want %q", i, cfg.allowedURL[i].String(), wantAllowed[i])
		}
	}

	if len(cfg.excludedURL) != 1 || cfg.excludedURL[0].String() != "https://example.com/private" {
		t.Errorf("excludedURL = %v; want [%q]", cfg.excludedURL, "https://example.com/private")
	}
}

func TestNewConfigWithOptionsInvalidBaseURL(t *testing.T) {
	opts := &Config{
		BaseURL: "://invalid",
	}
	_, err := NewConfigWithOptions(opts)
	if !errors.Is(err, errInvalidBaseURL) {
		t.Errorf("expected %v, got %v", errInvalidBaseURL, err)
	}
}

func TestNewConfigWithOptionsGroupFlags(t *testing.T) {
	tests := []struct {
		name, selector, regex string
		wantErr               bool
	}{
		{name: "both provided", selector: "#client", regex: `Client (\w+)`},
		{name: "neither provided"},
		{name: "selector only", selector: "#client", wantErr: true},
		{name: "regex only", regex: "Client", wantErr: true},
		{name: "invalid regex", selector: "#client", regex: "(", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := NewConfigWithOptions(&Config{
				BaseURL:       "https://example.com",
				OutputFile:    "report.csv",
				GroupSelector: tt.selector,
				GroupRegex:    tt.regex,
			})
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.SummaryFile; got != "report.summary.csv" {
				t.Errorf("SummaryFile = %q; want %q", got, "report.summary.csv")
			}
			if tt.regex == "" {
				if cfg.groupMatcher != nil {
					t.Error("groupMatcher should be nil without a regex")
				}
				return
			}
			if !cfg.groupMatcher.MatchString("CLIENT acme") {
				t.Errorf("group regex should be case-insensitive: %v", cfg.groupMatcher)
			}
		})
	}
}

func TestNewConfigWithOptionsStoredHostsLowercase(t *testing.T) {
	opts := &Config{
		BaseURL:      "https://WWW.FRANCETRAVAIL.FR/Region/Corse/",
		AllowedURLs:  "https://WWW.FRANCETRAVAIL.FR,https://Sub.Example.com",
		ExcludedURLs: "https://Sub.Example.com/Prive",
	}
	cfg, err := NewConfigWithOptions(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for i := range cfg.allowedURL {
		if got := cfg.allowedURL[i].Host; got != strings.ToLower(got) {
			t.Errorf("allowedURL[%d].Host = %q; want lowercase", i, got)
		}
	}
	for i := range cfg.excludedURL {
		if got := cfg.excludedURL[i].Host; got != strings.ToLower(got) {
			t.Errorf("excludedURL[%d].Host = %q; want lowercase", i, got)
		}
	}
}

func TestNewConfigWithOptionsInvalidAllowedURL(t *testing.T) {
	opts := &Config{
		BaseURL:     "https://example.com",
		AllowedURLs: "://bad",
	}
	_, err := NewConfigWithOptions(opts)
	if err == nil {
		t.Fatal("expected error for invalid allowed URL, got nil")
	}
}

func TestNewConfigInvalidBaseURL(t *testing.T) {
	saveArgs := os.Args
	defer func() { os.Args = saveArgs }()

	os.Args = []string{"linkcheck", "-config", configTestFile(t), "-base", "://invalid"}
	_, err := NewConfig()
	if err == nil {
		t.Fatal("NewConfig() expected error for invalid base URL, got nil")
	}
}

func TestPrintUsage(t *testing.T) {
	saveStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() { os.Stderr = saveStderr }()

	printUsage()
	w.Close()

	var buf bytes.Buffer
	if _, err := buf.ReadFrom(r); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "Usage:") {
		t.Errorf("usage output missing 'Usage:', got %q", buf.String())
	}
	if !strings.Contains(buf.String(), "-base") {
		t.Errorf("usage output missing '-base' flag, got %q", buf.String())
	}
}

func TestSummaryPathForOutput(t *testing.T) {
	tests := []struct{ in, want string }{
		{"out.csv", "out.summary.csv"},
		{"out.txt", "out.summary.csv"},
		{"path/to/result.CSV", "path/to/result.summary.csv"},
		{"/tmp/a.b/out", "/tmp/a.b/out.summary.csv"},
		{"/home/user/my.dir/report.csv", "/home/user/my.dir/report.summary.csv"},
		{"out", "out.summary.csv"},
		{"", ".summary.csv"},
	}
	for _, tt := range tests {
		if got := summaryPathForOutput(tt.in); got != tt.want {
			t.Errorf("summaryPathForOutput(%q) = %q; want %q", tt.in, got, tt.want)
		}
	}
}

func TestDefaultOutputFileFromURLInvalid(t *testing.T) {
	if got := defaultOutputFileFromURL("://invalid"); got != "" {
		t.Errorf("defaultOutputFileFromURL(invalid) = %q; want empty", got)
	}
}

func TestNewConfigWithOptionsMaxLinksZeroDefaults(t *testing.T) {
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:  "https://example.com",
		MaxLinks: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxLinks != defaultMaxLinks {
		t.Errorf("MaxLinks = %d; want default %d", cfg.MaxLinks, defaultMaxLinks)
	}
}

func TestNewConfigWithOptionsRenderTabs(t *testing.T) {
	tests := []struct {
		name string
		tabs int
		want int
	}{
		{name: "zero uses default", tabs: 0, want: defaultRenderTabs},
		{name: "explicit value", tabs: 4, want: 4},
		{name: "clamped to maximum", tabs: maxRenderTabs + 1, want: maxRenderTabs},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := NewConfigWithOptions(&Config{
				BaseURL:    "https://example.com",
				RenderTabs: tt.tabs,
			})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.RenderTabs != tt.want {
				t.Errorf("RenderTabs = %d; want %d", cfg.RenderTabs, tt.want)
			}
		})
	}
}

func TestNewConfigHelp(t *testing.T) {
	saveArgs := os.Args
	defer func() { os.Args = saveArgs }()

	os.Args = []string{"pipolinkcheck", "-config", configTestFile(t), "-h"}
	if _, err := NewConfig(); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("NewConfig(-h) error = %v; want %v", err, flag.ErrHelp)
	}
}

func TestNewConfigWithOptionsURLListTrimsSpaces(t *testing.T) {
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:      "https://example.com/",
		AllowedURLs:  " https://example.com , https://cdn.example.com , ",
		ExcludedURLs: " https://example.com/private , ",
	})
	if err != nil {
		t.Fatal(err)
	}

	wantAllowed := []string{"https://example.com", "https://cdn.example.com"}
	if len(cfg.allowedURL) != len(wantAllowed) {
		t.Fatalf("allowedURL length = %d; want %d", len(cfg.allowedURL), len(wantAllowed))
	}
	for i := range wantAllowed {
		if got := cfg.allowedURL[i].String(); got != wantAllowed[i] {
			t.Errorf("allowedURL[%d] = %q; want %q", i, got, wantAllowed[i])
		}
	}

	wantExcluded := []string{"https://example.com/private"}
	if len(cfg.excludedURL) != len(wantExcluded) {
		t.Fatalf("excludedURL length = %d; want %d", len(cfg.excludedURL), len(wantExcluded))
	}
	for i := range wantExcluded {
		if got := cfg.excludedURL[i].String(); got != wantExcluded[i] {
			t.Errorf("excludedURL[%d] = %q; want %q", i, got, wantExcluded[i])
		}
	}
}

func TestNewConfigWithOptionsRejectsNonHTTPBaseURL(t *testing.T) {
	for _, base := range []string{"example.com", "ftp://example.com", "https://"} {
		if _, err := NewConfigWithOptions(&Config{BaseURL: base}); !errors.Is(err, errInvalidBaseURL) {
			t.Errorf("NewConfigWithOptions(BaseURL=%q) error = %v; want %v", base, err, errInvalidBaseURL)
		}
	}
}

func TestNewConfigFromTOMLFile(t *testing.T) {
	saveArgs := os.Args
	defer func() { os.Args = saveArgs }()

	path := configTestFile(t)

	os.Args = []string{"linkcheck", "-config", path}

	cfg, err := NewConfig()
	if err != nil {
		t.Fatalf("NewConfig() unexpected error: %v", err)
	}

	if cfg.BaseURL != "https://toml.example.com/" {
		t.Errorf("BaseURL = %q; want %q", cfg.BaseURL, "https://toml.example.com/")
	}
	if cfg.MaxReqs != 7 {
		t.Errorf("MaxReqs = %d; want 7", cfg.MaxReqs)
	}
	if !cfg.LogAll {
		t.Error("LogAll = false; want true from config file")
	}
	if cfg.OutputFile != "/tmp/toml-results.csv" {
		t.Errorf("OutputFile = %q; want %q", cfg.OutputFile, "/tmp/toml-results.csv")
	}
	// Unset keys keep their built-in defaults.
	if cfg.UserAgent != defaultUserAgent {
		t.Errorf("UserAgent = %q; want default %q", cfg.UserAgent, defaultUserAgent)
	}
}

func checkConfigOptions(t *testing.T, cfg *Config, want Config, allowed, excluded []string) {
	t.Helper()
	got := *cfg
	got.allowedURL = nil
	got.excludedURL = nil
	got.groupMatcher = nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("config = %+v; want %+v", got, want)
	}
	var gotAllowed, gotExcluded []string
	for _, u := range cfg.allowedURL {
		gotAllowed = append(gotAllowed, u.String())
	}
	for _, u := range cfg.excludedURL {
		gotExcluded = append(gotExcluded, u.String())
	}
	if !reflect.DeepEqual(gotAllowed, allowed) || !reflect.DeepEqual(gotExcluded, excluded) {
		t.Errorf("parsed URLs = %v, %v; want %v, %v", gotAllowed, gotExcluded, allowed, excluded)
	}
	if cfg.groupMatcher == nil || !cfg.groupMatcher.MatchString("CLIENT acme") {
		t.Errorf("group matcher = %v; want case-insensitive match", cfg.groupMatcher)
	}
}

func TestNewConfigAllOptions(t *testing.T) {
	saveArgs := os.Args
	defer func() { os.Args = saveArgs }()
	os.Args = []string{"linkcheck", "-config", configTestFile(t)}
	cfg, err := NewConfig()
	if err != nil {
		t.Fatal(err)
	}
	checkConfigOptions(t, cfg, Config{
		BaseURL: "https://toml.example.com/", AllowedURLs: "/docs,https://cdn.example.com/",
		ExcludedURLs: "/private,https://other.example.com/", MaxReqs: 7, Workers: 3,
		MaxLinks: 123, OutputFile: "toml.csv", SummaryFile: "toml.summary.csv",
		UserAgent: "TomlBot/1.0", LogAll: true, LogExcluded: true, InsecureTLS: true,
		NoExternal: true, RenderTabs: 6, ChromeProfile: "toml-profile",
		GroupSelector: "#group", GroupRegex: `Client (\w+)`, Headed: true, Login: true,
	}, []string{"https://toml.example.com/docs", "https://cdn.example.com/"},
		[]string{"https://toml.example.com/private", "https://other.example.com/"})
}

func TestNewConfigAllOptionsOverridden(t *testing.T) {
	saveArgs := os.Args
	defer func() { os.Args = saveArgs }()
	os.Args = []string{"linkcheck", "-config", configTestFile(t),
		"-base", "https://flags.example.com/", "-allowed", "/public", "-excluded", "/secret",
		"-maxreqs", "9", "-workers", "5", "-maxlinks", "456", "-output", "flags.csv",
		"-user-agent", "FlagBot/1.0", "-verbose=true", "-log-all=false", "-log-excluded=false",
		"-insecure-tls=false", "-no-external=false", "-render-tabs", "8", "-chrome-profile", "flag-profile",
		"-group-selector", "#client", "-group-regex", `CLIENT (\w+)`, "-headed=false", "-login=false"}
	cfg, err := NewConfig()
	if err != nil {
		t.Fatal(err)
	}
	checkConfigOptions(t, cfg, Config{
		BaseURL: "https://flags.example.com/", AllowedURLs: "/public", ExcludedURLs: "/secret",
		MaxReqs: 9, Workers: 5, MaxLinks: 456, OutputFile: "flags.csv", SummaryFile: "flags.summary.csv",
		UserAgent: "FlagBot/1.0", Verbose: true, RenderTabs: 8, ChromeProfile: "flag-profile",
		GroupSelector: "#client", GroupRegex: `CLIENT (\w+)`,
	}, []string{"https://flags.example.com/public"}, []string{"https://flags.example.com/secret"})
}

func TestNewConfigTOMLFileOverriddenByFlags(t *testing.T) {
	saveArgs := os.Args
	defer func() { os.Args = saveArgs }()

	os.Args = []string{
		"linkcheck", "-config", configTestFile(t),
		"-maxreqs", "12",
	}

	cfg, err := NewConfig()
	if err != nil {
		t.Fatalf("NewConfig() unexpected error: %v", err)
	}

	if cfg.BaseURL != "https://toml.example.com/" {
		t.Errorf("BaseURL = %q; want %q from config file", cfg.BaseURL, "https://toml.example.com/")
	}
	if cfg.MaxReqs != 12 {
		t.Errorf("MaxReqs = %d; want 12 from command line", cfg.MaxReqs)
	}
}

func TestApplyConfigFileErrors(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		if err := applyConfigFile(&Config{}, filepath.Join(t.TempDir(), "absent.toml")); err == nil {
			t.Error("applyConfigFile() expected error for missing file, got nil")
		}
	})
	t.Run("unknown key", func(t *testing.T) {
		if err := applyConfigFile(&Config{}, configTestFile(t)); err == nil {
			t.Error("applyConfigFile() expected error for unknown key, got nil")
		}
	})
	t.Run("wrong type", func(t *testing.T) {
		if err := applyConfigFile(&Config{}, configTestFile(t)); err == nil {
			t.Error("applyConfigFile() expected error for wrong value type, got nil")
		}
	})
}

func TestNewConfigMultipleAllowedAndExcludedURLs(t *testing.T) {
	saveArgs := os.Args
	defer func() { os.Args = saveArgs }()

	t.Run("command line", func(t *testing.T) {
		os.Args = []string{
			"linkcheck",
			"-config", configTestFile(t),
			"-base", "https://example.com",
			"-allowed", " https://example.com , /docs , https://sub.example.com/,",
			"-excluded", "https://example.com/private, /admin ,https://third-party.net,",
		}

		cfg, err := NewConfig()
		if err != nil {
			t.Fatalf("NewConfig() unexpected error: %v", err)
		}

		wantAllowed := []string{
			"https://example.com",
			"https://example.com/docs",
			"https://sub.example.com/",
		}
		if len(cfg.allowedURL) != len(wantAllowed) {
			t.Fatalf("allowedURL length = %d; want %d", len(cfg.allowedURL), len(wantAllowed))
		}
		for i := range wantAllowed {
			if got := cfg.allowedURL[i].String(); got != wantAllowed[i] {
				t.Errorf("allowedURL[%d] = %q; want %q", i, got, wantAllowed[i])
			}
		}

		wantExcluded := []string{
			"https://example.com/private",
			"https://example.com/admin",
			"https://third-party.net",
		}
		if len(cfg.excludedURL) != len(wantExcluded) {
			t.Fatalf("excludedURL length = %d; want %d", len(cfg.excludedURL), len(wantExcluded))
		}
		for i := range wantExcluded {
			if got := cfg.excludedURL[i].String(); got != wantExcluded[i] {
				t.Errorf("excludedURL[%d] = %q; want %q", i, got, wantExcluded[i])
			}
		}
	})

	t.Run("TOML file", func(t *testing.T) {
		os.Args = []string{"linkcheck", "-config", configTestFile(t)}

		cfg, err := NewConfig()
		if err != nil {
			t.Fatalf("NewConfig() unexpected error: %v", err)
		}

		wantAllowed := []string{
			"https://example.com",
			"https://example.com/docs",
			"https://sub.example.com/",
		}
		if len(cfg.allowedURL) != len(wantAllowed) {
			t.Fatalf("allowedURL length = %d; want %d", len(cfg.allowedURL), len(wantAllowed))
		}
		for i := range wantAllowed {
			if got := cfg.allowedURL[i].String(); got != wantAllowed[i] {
				t.Errorf("allowedURL[%d] = %q; want %q", i, got, wantAllowed[i])
			}
		}

		wantExcluded := []string{
			"https://example.com/private",
			"https://example.com/admin",
			"https://third-party.net/",
		}
		if len(cfg.excludedURL) != len(wantExcluded) {
			t.Fatalf("excludedURL length = %d; want %d", len(cfg.excludedURL), len(wantExcluded))
		}
		for i := range wantExcluded {
			if got := cfg.excludedURL[i].String(); got != wantExcluded[i] {
				t.Errorf("excludedURL[%d] = %q; want %q", i, got, wantExcluded[i])
			}
		}
	})
}

func TestNewConfigTOMLAllowedExcludedArrays(t *testing.T) {
	saveArgs := os.Args
	defer func() { os.Args = saveArgs }()

	os.Args = []string{"linkcheck", "-config", configTestFile(t)}

	cfg, err := NewConfig()
	if err != nil {
		t.Fatalf("NewConfig() unexpected error: %v", err)
	}

	wantAllowed := []string{
		"https://example.com",
		"https://example.com/docs",
		"https://sub.example.com/",
	}
	if len(cfg.allowedURL) != len(wantAllowed) {
		t.Fatalf("allowedURL length = %d; want %d", len(cfg.allowedURL), len(wantAllowed))
	}
	for i := range wantAllowed {
		if got := cfg.allowedURL[i].String(); got != wantAllowed[i] {
			t.Errorf("allowedURL[%d] = %q; want %q", i, got, wantAllowed[i])
		}
	}

	wantExcluded := []string{
		"https://example.com/private",
		"https://example.com/admin",
		"https://third-party.net/",
	}
	if len(cfg.excludedURL) != len(wantExcluded) {
		t.Fatalf("excludedURL length = %d; want %d", len(cfg.excludedURL), len(wantExcluded))
	}
	for i := range wantExcluded {
		if got := cfg.excludedURL[i].String(); got != wantExcluded[i] {
			t.Errorf("excludedURL[%d] = %q; want %q", i, got, wantExcluded[i])
		}
	}
}
