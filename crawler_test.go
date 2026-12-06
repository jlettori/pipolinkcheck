package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// sharedTestBrowser is a single Chrome shared across the whole test suite,
// started once in TestMain. Tests run in parallel against it; each Crawler
// reuses it without owning/closing it.
var sharedTestBrowser *browserRenderer

func TestConcurrentEnqueueRespectsMaxLinks(t *testing.T) {
	for range 20 {
		c := newCrawler(context.Background(), &Config{MaxLinks: 10, Workers: 1}, nil)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range 200 {
			wg.Go(func() {
				<-start
				c.enqueueLink(Link{URL: fmt.Sprintf("https://example.com/%d", i)})
			})
		}
		close(start)
		wg.Wait()
		if got := c.visitedCount.Load(); got != 10 {
			t.Fatalf("enqueued %d links, want 10", got)
		}
		c.rateLimiter.Stop()
	}
}

func TestEnqueuePromotesAssetAtLimitConcurrently(t *testing.T) {
	c := newCrawler(context.Background(), &Config{MaxLinks: 1, Workers: 1}, nil)
	defer c.rateLimiter.Stop()
	url := "https://example.com/page"
	c.enqueueLink(Link{URL: url})
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() { c.enqueueLink(Link{URL: url, Follow: true}) })
	}
	wg.Wait()
	c.enqueueLink(Link{URL: "https://example.com/other", Follow: true})
	if got := c.visitedCount.Load(); got != 1 {
		t.Errorf("unique count = %d, want 1", got)
	}
	if got := len(c.linkCh); got != 2 {
		t.Fatalf("queued links = %d, want asset and one follow", got)
	}
	asset, page := <-c.linkCh, <-c.linkCh
	if asset.Follow || !page.Follow || page.URL != url {
		t.Errorf("unexpected queued links: %+v, %+v", asset, page)
	}
	c.wg.Done()
	c.wg.Done()
	c.wg.Wait()
}

func TestEnqueueCancelledPromotionBalancesWaitGroup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := newCrawler(ctx, &Config{MaxLinks: 1, Workers: 1}, nil)
	defer c.rateLimiter.Stop()
	defer cancel()
	c.linkCh = make(chan Link, 1)
	c.enqueueLink(Link{URL: "https://example.com/page"})
	done := make(chan struct{})
	go func() {
		c.enqueueLink(Link{URL: "https://example.com/page", Follow: true})
		close(done)
	}()
	// Wait until the promotion has been admitted and is blocked on the queue.
	deadline := time.Now().Add(time.Second)
	for {
		c.admissionMu.Lock()
		followed, _ := c.visited.Load("https://example.com/page")
		c.admissionMu.Unlock()
		if followed == true {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("promotion was not admitted")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	<-c.linkCh
	c.wg.Done()
	finished := make(chan struct{})
	go func() { c.wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("cancelled promotion leaked a WaitGroup count")
	}
}

func TestSoft404Redirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.Redirect(w, r, "/error", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<html><body>page</body></html>")
	}))
	defer server.Close()
	for _, tc := range []struct {
		name, target, option string
		broken               bool
	}{
		{"configured", "/missing", "/error", true},
		{"disabled", "/missing", "", false},
		{"other destination", "/missing", "/other", false},
		{"direct visit", "/error", "/error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{BaseURL: server.URL, OutputFile: t.TempDir() + "/out.csv", LogAll: true}
			if err := newFlagSet(cfg).Parse([]string{"-soft-404-url", tc.option}); err != nil {
				t.Fatal(err)
			}
			cfg, err := NewConfigWithOptions(cfg)
			if err != nil {
				t.Fatal(err)
			}
			c := newCrawlerWithStore(t.Context(), cfg, nil, sharedTestBrowser, nil)
			defer c.rateLimiter.Stop()
			c.processRendered(Link{URL: server.URL + tc.target, Follow: true})
			select {
			case result := <-c.resultCh:
				if result.broken != tc.broken || (tc.broken && (result.statusCode != 200 || !strings.Contains(result.errorMsg, server.URL+"/error"))) {
					t.Fatalf("result = %+v, want broken=%v with HTTP 200 and destination", result, tc.broken)
				}
			default:
				t.Fatal("missing result")
			}
		})
	}
}

func TestProcessRedirectResolvesRelativeLinksFromFinalURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/dir/page", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, `<html><body><a href="child">child</a></body></html>`)
	}))
	defer server.Close()
	cfg, err := NewConfigWithOptions(&Config{BaseURL: server.URL, OutputFile: t.TempDir() + "/test.csv"})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()
	c.processRendered(Link{URL: server.URL + "/start", Follow: true})
	select {
	case link := <-c.linkCh:
		if link.URL != server.URL+"/dir/child" || link.SourcePage != server.URL+"/dir/page" {
			t.Errorf("redirect link = %+v", link)
		}
		c.wg.Done()
	default:
		t.Fatal("no link extracted from redirected page")
	}
}

func TestWorkerWaitsForProcessingCapacityBeforeRateSlot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newCrawler(ctx, &Config{MaxLinks: 10, MaxReqs: 2, Workers: 1}, nil)
	defer c.rateLimiter.Stop()
	for range cap(c.procSem) {
		c.procSem <- struct{}{}
	}
	c.wg.Add(1)
	go c.worker()
	c.linkCh <- Link{URL: "https://example.com"}
	close(c.linkCh)
	time.Sleep(100 * time.Millisecond)
	c.rateLimiter.mu.Lock()
	next := c.rateLimiter.nextAllowed
	c.rateLimiter.mu.Unlock()
	if !next.IsZero() {
		t.Error("worker reserved a rate slot while processing capacity was full")
	}
	// Cancel before releasing capacity so processing does not need a browser.
	cancel()
	<-c.procSem
	c.wg.Wait()
}

func TestMain(m *testing.M) {
	// Linux CI runners disable unprivileged user namespaces, which makes
	// Chrome's sandbox abort at startup. Tests only visit local httptest
	// servers, so disable the sandbox here; production crawls keep it.
	b, err := newBrowserRenderer(context.Background(), "", false, defaultRenderTabs, false, "", chromedp.NoSandbox)
	if err != nil {
		fmt.Fprintf(os.Stderr, "could not start shared Chrome: %v\n", err)
		os.Exit(1)
	}
	b.wait = 0 // tests use static pages; skip the JavaScript-settle wait
	sharedTestBrowser = b

	code := m.Run()

	b.Close()
	os.Exit(code)
}

// mustNewCrawler creates a Crawler for tests, failing the test if construction fails.
func mustNewCrawler(t *testing.T, cfg *Config) *Crawler {
	t.Helper()
	t.Parallel()
	rw, err := newResultWriter(cfg.OutputFile)
	if err != nil {
		t.Fatalf("newResultWriter() unexpected error: %v", err)
	}
	// Existing helper tests cover the in-memory scheduler; durable crawler
	// behavior is exercised with an explicitly injected temporary store.
	c := newCrawler(t.Context(), cfg, rw)
	c.browser = sharedTestBrowser
	return c
}

// mustNewBrowser returns the shared Chrome renderer for tests.
func mustNewBrowser(t *testing.T) *browserRenderer {
	t.Helper()
	return sharedTestBrowser
}

func TestRunReportsOperationalFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	for _, kind := range []string{"browser", "result", "summary-create", "summary-write"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "summary-write" {
				if _, err := os.Stat("/dev/full"); err != nil {
					t.Skip("/dev/full unavailable")
				}
			}
			cfg, err := NewConfigWithOptions(&Config{BaseURL: server.URL, OutputFile: t.TempDir() + "/out.csv", Workers: 2})
			if err != nil {
				t.Fatal(err)
			}
			rw, err := newResultWriter(cfg.OutputFile)
			if err != nil {
				t.Fatal(err)
			}
			browser := sharedTestBrowser
			switch kind {
			case "browser":
				browser = nil
			case "result":
				if err := rw.file.Close(); err != nil {
					t.Fatal(err)
				}
			case "summary-create":
				cfg.SummaryFile = t.TempDir()
			case "summary-write":
				cfg.SummaryFile = "/dev/full"
			}
			c := newCrawlerWithStore(context.Background(), cfg, rw, browser, nil)
			defer c.Close()
			if err := c.Run(); err == nil {
				t.Fatalf("%s failure was not reported", kind)
			}
		})
	}
}

func TestCrawlerCloseReportsWriterFailure(t *testing.T) {
	cfg, err := NewConfigWithOptions(&Config{BaseURL: "http://example.com", OutputFile: t.TempDir() + "/out.csv"})
	if err != nil {
		t.Fatal(err)
	}
	rw, err := newResultWriter(cfg.OutputFile)
	if err != nil {
		t.Fatal(err)
	}
	c := newCrawlerWithStore(context.Background(), cfg, rw, sharedTestBrowser, nil)
	if err := rw.file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err == nil {
		t.Fatal("close failure was not reported")
	}
}

func TestNewCrawler(t *testing.T) {
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     "https://example.com",
		AllowedURLs: "https://example.com",
		MaxReqs:     10,
		Workers:     5,
		UserAgent:   "test-agent",
		OutputFile:  t.TempDir() + "/test_output.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	if c.cfg.BaseURL != cfg.BaseURL {
		t.Errorf("BaseURL = %q; want %q", c.cfg.BaseURL, cfg.BaseURL)
	}
	if c.cfg.Workers != cfg.Workers {
		t.Errorf("Workers = %d; want %d", c.cfg.Workers, cfg.Workers)
	}
	if c.rateLimiter == nil {
		t.Error("rateLimiter should not be nil")
	}
	if c.browser == nil {
		t.Error("browser should not be nil")
	}
	if c.linkCh == nil {
		t.Error("linkChan should not be nil")
	}
	if c.resultCh == nil {
		t.Error("results should not be nil")
	}
	if c.resultW == nil {
		t.Error("resultW should not be nil")
	}
}

func TestProcess_404(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("<html><body>not found</body></html>"))
	}))
	defer server.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:    server.URL,
		UserAgent:  "test",
		OutputFile: t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	c.processRendered(Link{SourcePage: server.URL, URL: server.URL + "/broken", Follow: true})

	select {
	case res := <-c.resultCh:
		if res.statusCode != 404 {
			t.Errorf("expected status 404, got %d", res.statusCode)
		}
		if res.brokenURL != server.URL+"/broken" {
			t.Errorf("expected URL %s, got %s", server.URL+"/broken", res.brokenURL)
		}
		if res.mimeType != "text/html" {
			t.Errorf("mimeType = %q; want %q", res.mimeType, "text/html")
		}
	default:
		t.Error("expected a broken link result for 404")
	}
}

func TestProcess_200HTML(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="/page1">link</a>`))
	}))
	defer server.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     server.URL,
		AllowedURLs: server.URL,
		UserAgent:   "test",
		OutputFile:  t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	c.processRendered(Link{SourcePage: server.URL, URL: server.URL + "/", Follow: true})

	if _, ok := c.visited.Load(server.URL + "/page1"); !ok {
		t.Error("expected /page1 to be visited")
	}
}

func TestProcess_NonHTML(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok": true}`))
	}))
	defer server.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     server.URL,
		AllowedURLs: server.URL,
		UserAgent:   "test",
		OutputFile:  t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	c.processRendered(Link{SourcePage: server.URL, URL: server.URL + "/", Follow: true})

	count := 0
	c.visited.Range(func(_, _ any) bool {
		count++
		return true
	})
	if count != 0 {
		t.Error("expected no visited URLs for non-HTML content")
	}
}

func TestProcessVerbose(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="/ok">link</a>`))
	}))
	defer server.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     server.URL,
		AllowedURLs: server.URL,
		UserAgent:   "test",
		Verbose:     true,
		OutputFile:  t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	c.processRendered(Link{SourcePage: server.URL, URL: server.URL + "/", Follow: true})

	if _, ok := c.visited.Load(server.URL + "/ok"); !ok {
		t.Error("expected /ok to be visited")
	}
}

func TestProcessExcluded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:      server.URL,
		AllowedURLs:  server.URL,
		ExcludedURLs: server.URL + "/excluded",
		UserAgent:    "test",
		OutputFile:   t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	c.processRendered(Link{SourcePage: server.URL, URL: server.URL + "/excluded", Follow: true})

	count := 0
	c.visited.Range(func(_, _ any) bool {
		count++
		return true
	})
	if count != 0 {
		t.Error("expected no visited URLs for excluded link")
	}
}

func TestLogExcludedScope(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/excluded", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html></html>"))
	}))
	defer server.Close()
	cfg, err := NewConfigWithOptions(&Config{BaseURL: server.URL, ExcludedURLs: "/excluded", NoExternal: true, LogExcluded: true, OutputFile: t.TempDir() + "/out.csv"})
	if err != nil {
		t.Fatal(err)
	}
	rw, err := newResultWriter(cfg.OutputFile)
	if err != nil {
		t.Fatal(err)
	}
	c := newCrawlerWithStore(t.Context(), cfg, rw, sharedTestBrowser, nil)
	defer c.Close()
	link := Link{URL: server.URL + "/excluded", SourcePage: server.URL, LinkName: "private", Selector: "a", Group: "group", Follow: true}
	c.processRendered(link)
	res := <-c.resultCh
	if res.statusCode != 1001 || res.errorMsg != "Excluded" || res.broken || res.brokenURL != link.URL || res.sourcePage != link.SourcePage || res.linkName != link.LinkName || res.selector != link.Selector || res.group != link.Group {
		t.Fatalf("unexpected exclusion row: %+v", res)
	}
	if requests.Load() != 0 || c.stats.For(link.Group).snapshot().totalErrors != 0 {
		t.Fatal("excluded link was fetched or counted as an error")
	}
	c.resultW.writeBrokenLink(res)
	c.resultW.flush()
	data, err := os.ReadFile(cfg.OutputFile)
	if err != nil || !strings.Contains(string(data), ";1001;Excluded;group") {
		t.Fatalf("CSV missing exclusion row: %s (%v)", data, err)
	}
	c.processRendered(Link{URL: "http://outside.invalid/", Follow: true})
	select {
	case res := <-c.resultCh:
		t.Fatalf("outside scope was logged as excluded: %+v", res)
	default:
	}
	link.URL = server.URL + "/redirect"
	c.processRendered(link)
	res = <-c.resultCh
	if res.brokenURL != server.URL+"/excluded" || res.errorMsg != "Excluded (already fetched)" || res.statusCode != 1001 {
		t.Fatalf("unexpected redirect exclusion: %+v", res)
	}
	cfg.LogExcluded = false
	c.processRendered(Link{URL: server.URL + "/excluded", Follow: true})
	select {
	case res := <-c.resultCh:
		t.Fatalf("disabled logging emitted row: %+v", res)
	default:
	}
}

func TestProcessNonHTMLInitial(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok": true}`))
	}))
	defer server.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     server.URL,
		AllowedURLs: server.URL,
		UserAgent:   "test",
		OutputFile:  t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	c.processRendered(Link{SourcePage: "", URL: server.URL + "/", Follow: true})

	select {
	case res := <-c.resultCh:
		if res.errorMsg != "initial URL is not an HTML page" {
			t.Errorf("expected error about non-HTML initial URL, got %q", res.errorMsg)
		}
	default:
		t.Error("expected a result for non-HTML initial URL")
	}
}

func TestProcessNonHyperlinkBroken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("not found"))
	}))
	defer server.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     server.URL,
		AllowedURLs: server.URL,
		UserAgent:   "test",
		OutputFile:  t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	c.processRendered(Link{SourcePage: server.URL, URL: server.URL + "/img.png"})

	select {
	case res := <-c.resultCh:
		if res.statusCode != 404 {
			t.Errorf("expected 404, got %d", res.statusCode)
		}
	default:
		t.Error("expected a broken link result")
	}
}

func TestCrawlerClose(t *testing.T) {
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     "https://example.com",
		AllowedURLs: "https://example.com",
		MaxReqs:     10,
		Workers:     2,
		UserAgent:   "test",
		OutputFile:  t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	c.Close()

	_, err = os.Stat(cfg.OutputFile)
	if os.IsNotExist(err) {
		t.Fatal("output file should exist after Close")
	}
}

func TestRun(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="/page1">Page 1</a><a href="/page2">Page 2</a>`))
	}))
	defer server.Close()

	outputFile := t.TempDir() + "/test_output.csv"
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     server.URL + "/",
		AllowedURLs: server.URL,
		MaxReqs:     1000,
		Workers:     2,
		UserAgent:   "test",
		OutputFile:  outputFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	c.Run()
	c.Close()

	records, err := readCSV(outputFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) < 1 {
		t.Fatal("expected at least header row")
	}
	if records[0][0] != "MIME Type" {
		t.Errorf("header[0] = %q; want %q", records[0][0], "MIME Type")
	}
}

func TestRunWithBrokenLinks(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/broken" {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte("<html><body>not found</body></html>"))
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="/broken">Broken</a><a href="/ok">OK</a>`))
	}))
	defer server.Close()

	outputFile := t.TempDir() + "/test_output.csv"
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     server.URL + "/",
		AllowedURLs: server.URL,
		MaxReqs:     1000,
		Workers:     2,
		UserAgent:   "test",
		OutputFile:  outputFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	c.Run()
	c.Close()

	records, err := readCSV(outputFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 rows (header + 1 broken), got %d", len(records))
	}
	if records[0][0] != "MIME Type" {
		t.Errorf("header[0] = %q; want %q", records[0][0], "MIME Type")
	}
	if records[1][0] != "text/html" {
		t.Errorf("mime type = %q; want %q", records[1][0], "text/html")
	}
	if records[1][5] != "404" {
		t.Errorf("expected status 404, got %q", records[1][5])
	}
	if records[1][4] != server.URL+"/broken" {
		t.Errorf("broken URL = %q; want %q", records[1][4], server.URL+"/broken")
	}
}

func TestRunWithoutLogAllOmitsVisitedLinks(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="/ok">OK</a>`))
	}))
	defer server.Close()

	outputFile := t.TempDir() + "/test_output.csv"
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     server.URL + "/",
		AllowedURLs: server.URL,
		MaxReqs:     1000,
		Workers:     2,
		UserAgent:   "test",
		OutputFile:  outputFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	c.Run()
	c.Close()

	records, err := readCSV(outputFile)
	if err != nil {
		t.Fatal(err)
	}
	// Without -log-all the CSV contains only the header; this site has no broken links.
	if len(records) != 1 {
		t.Fatalf("expected header only, got %d rows", len(records))
	}
}

func TestRunWithLogAllWritesAllVisitedLinksToCSV(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/broken" {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte("<html><body>not found</body></html>"))
			return
		}
		if r.URL.Path == "/redir" {
			http.Redirect(w, r, serverURL(r)+"/ok", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="/broken">Broken</a><a href="/ok">OK</a>`))
	}))
	defer server.Close()

	outputFile := t.TempDir() + "/test_output.csv"
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     server.URL + "/",
		AllowedURLs: server.URL,
		MaxReqs:     1000,
		Workers:     2,
		UserAgent:   "test",
		OutputFile:  outputFile,
		LogAll:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	c.Run()
	c.Close()

	records, err := readCSV(outputFile)
	if err != nil {
		t.Fatal(err)
	}

	// Header renamed Broken Link -> Link.
	if got := records[0][4]; got != "Link" {
		t.Fatalf("header[4] = %q; want %q", got, "Link")
	}

	rows := records[1:]
	if len(rows) == 0 {
		t.Fatal("expected CSV rows for visited and broken links")
	}

	counts := map[string]int{}
	brokenSeen := 0
	for _, r := range rows {
		counts[r[4]]++
		if r[4] == server.URL+"/broken" {
			brokenSeen++
			if r[5] != "404" {
				t.Errorf("broken status = %q; want 404", r[5])
			}
		}
		if r[4] == server.URL+"/ok" && r[5] != "200" {
			t.Errorf("visited /ok status = %q; want 200", r[5])
		}
	}

	// Every visited link appears; broken links are not duplicated.
	if counts[server.URL+"/"] != 1 {
		t.Errorf("root visited count = %d; want 1", counts[server.URL+"/"])
	}
	if counts[server.URL+"/ok"] != 1 {
		t.Errorf("/ok visited count = %d; want 1", counts[server.URL+"/ok"])
	}
	if brokenSeen != 1 {
		t.Errorf("broken count = %d; want 1", brokenSeen)
	}
}

func TestRunGroupingUsesSourceForRowsAndTargetForDiscovery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `<span id="client">A</span><a href="/next">next</a><a href="/broken">broken</a>`)
		case "/next":
			fmt.Fprint(w, `<span id="client">B</span><a href="/child">child</a>`)
		case "/broken":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `<span id="client">B</span>`)
		default:
			fmt.Fprint(w, `<span id="client">C</span>`)
		}
	}))
	defer server.Close()
	cfg, err := NewConfigWithOptions(&Config{BaseURL: server.URL + "/", AllowedURLs: server.URL, MaxReqs: 1000, Workers: 2, OutputFile: t.TempDir() + "/report.csv", GroupSelector: "#client", GroupRegex: `([A-Z])`, LogAll: true})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	c.Close()
	records, err := readCSV(cfg.OutputFile)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"/next": "A", "/broken": "A", "/child": "B"}
	for _, row := range records[1:] {
		for path, group := range want {
			if row[4] == server.URL+path {
				if row[7] != group {
					t.Errorf("%s group = %q; want %q", path, row[7], group)
				}
				delete(want, path)
			}
		}
	}
	if len(want) != 0 {
		t.Errorf("missing rows: %v", want)
	}
	summary, err := os.ReadFile(cfg.SummaryFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(summary), "A;Errors") {
		t.Errorf("summary missing source-group error: %s", summary)
	}
}

func TestRunWithGroupingWritesGroupedCSVAndSummary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/broken":
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte("<html><body>missing</body></html>"))
		default:
			w.Write([]byte(`<html><body><span id="client">Client ACME</span><a href="/broken">Broken</a><a href="/ok">OK</a></body></html>`))
		}
	}))
	defer server.Close()

	tmp := t.TempDir()
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:       server.URL + "/",
		AllowedURLs:   server.URL,
		MaxReqs:       1000,
		Workers:       2,
		UserAgent:     "test",
		OutputFile:    tmp + "/report.csv",
		GroupSelector: "#client",
		GroupRegex:    `Client (\w+)`,
		LogAll:        true,
	})
	if err != nil {
		t.Fatal(err)
	}

	c := mustNewCrawler(t, cfg)
	c.Run()
	c.Close()

	records, err := readCSV(cfg.OutputFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := records[0][7]; got != "Group" {
		t.Errorf("header[7] = %q; want %q", got, "Group")
	}
	groups := map[string]int{}
	for _, row := range records[1:] {
		groups[row[7]]++
	}
	if groups["ACME"] == 0 {
		t.Errorf("no rows carry group ACME: %v", groups)
	}

	summary, err := os.ReadFile(cfg.SummaryFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(summary), "ACME;Links enqueued") {
		t.Errorf("summary CSV missing group rows:\n%s", summary)
	}
	if _, err := os.Stat(tmp + "/report.log"); !os.IsNotExist(err) {
		t.Errorf("unexpected legacy .log file: %v", err)
	}
}

// Grouping must not change status reporting: a 404 page that lacks the group
// selector used to stall the group query until the fetch timeout, so the link
// surfaced as status 1002 (context deadline exceeded) instead of 404.
func TestRunWithGroupingReportsRealStatusForPageWithoutSelector(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/broken" {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte("<html><body>missing</body></html>"))
			return
		}
		w.Write([]byte(`<html><body><span id="client">Client ACME</span><a href="/broken">Broken</a></body></html>`))
	}))
	defer server.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:       server.URL + "/",
		AllowedURLs:   server.URL,
		MaxReqs:       1000,
		Workers:       2,
		UserAgent:     "test",
		OutputFile:    t.TempDir() + "/report.csv",
		GroupSelector: "#client",
		GroupRegex:    `Client (\w+)`,
	})
	if err != nil {
		t.Fatal(err)
	}

	c := mustNewCrawler(t, cfg)
	c.Run()
	c.Close()

	records, err := readCSV(cfg.OutputFile)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range records[1:] {
		if row[4] != server.URL+"/broken" {
			continue
		}
		found = true
		if row[5] != "404" {
			t.Errorf("broken status = %q; want 404; the group query must not fail the fetch", row[5])
		}
		// The 404 page has no group element, so the link keeps the group it
		// was discovered with instead of being reported under the empty group.
		if row[7] != "ACME" {
			t.Errorf("broken link group = %q; want ACME (group inherited from the source page)", row[7])
		}
	}
	if !found {
		t.Fatalf("no CSV row for the broken link; got rows: %v", records[1:])
	}

	summary, err := os.ReadFile(cfg.SummaryFile)
	if err != nil {
		t.Fatal(err)
	}
	// The error must be counted in the same group as the link enqueued it.
	if !strings.Contains(string(summary), "ACME;Errors by status code;404;1") {
		t.Errorf("summary does not count the 404 under group ACME:\n%s", summary)
	}
}

func TestRunWithLogAllStreamsCSVDuringCrawl(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCrawl := func() { releaseOnce.Do(func() { close(release) }) }

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			<-release
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="/ok">OK</a><a href="/slow">Slow</a>`))
	}))
	defer server.Close()
	defer releaseCrawl()

	outputFile := t.TempDir() + "/test_output.csv"
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     server.URL + "/",
		AllowedURLs: server.URL,
		MaxReqs:     1000,
		Workers:     2,
		UserAgent:   "test",
		OutputFile:  outputFile,
		LogAll:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)

	done := make(chan struct{})
	go func() {
		c.Run()
		c.Close()
		close(done)
	}()

	// A visited link must reach the CSV while the crawl is still running.
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, _ := os.ReadFile(outputFile)
		if strings.Contains(string(data), server.URL+"/ok") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("CSV was not updated during the crawl")
		}
		time.Sleep(10 * time.Millisecond)
	}

	releaseCrawl()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("crawl did not finish after releasing the slow request")
	}
}

func TestRunCancelsBlockedNavigation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRequest := func() { releaseOnce.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
	}))
	defer server.Close()
	defer releaseRequest()

	cfg, err := NewConfigWithOptions(&Config{BaseURL: server.URL, AllowedURLs: server.URL, OutputFile: t.TempDir() + "/report.csv"})
	if err != nil {
		t.Fatal(err)
	}
	rw, err := newResultWriter(cfg.OutputFile)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newCrawlerWithStore(ctx, cfg, rw, sharedTestBrowser, nil)
	defer c.Close()
	done := make(chan error, 1)
	go func() { done <- c.Run() }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("navigation did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run() = %v; want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("crawl did not stop after cancellation")
		releaseRequest()
		<-done
	}
	quick := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	defer quick.Close()
	if _, err := sharedTestBrowser.Fetch(quick.URL, false); err != nil {
		t.Errorf("fetch after cancellation: %v", err)
	}
}

func serverURL(r *http.Request) string {
	return "http://" + r.Host
}

func TestRunWithLogAllDoesNotAddLinksToSummary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="/ok">OK</a>`))
	}))
	defer server.Close()

	tmp := t.TempDir()
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     server.URL + "/",
		AllowedURLs: server.URL,
		MaxReqs:     1000,
		Workers:     2,
		UserAgent:   "test",
		OutputFile:  tmp + "/test_output.csv",
		LogAll:      true,
	})
	if err != nil {
		t.Fatal(err)
	}

	c := mustNewCrawler(t, cfg)
	c.Run()
	c.Close()

	data, err := os.ReadFile(cfg.SummaryFile)
	if err != nil {
		t.Fatal(err)
	}
	// -log-all targets the report CSV only; it must not inject link rows into
	// the summary, and no legacy .log file should be produced any more.
	if strings.Contains(string(data), "visited hyperlink") {
		t.Errorf("log-all leaked visited links into summary:\n%s", data)
	}
	if !strings.HasPrefix(string(data), "Group;Section;Key;Count") {
		t.Errorf("summary CSV missing header:\n%s", data)
	}
	if _, err := os.Stat(strings.TrimSuffix(cfg.OutputFile, ".csv") + ".log"); !os.IsNotExist(err) {
		t.Errorf("unexpected legacy .log file: %v", err)
	}
}

func TestProcessLinkOutsideAllowedStillChecked(t *testing.T) {
	// The broken link points to a server that is NOT part of the allowed URLs.
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("<html><body>not found</body></html>"))
	}))
	defer external.Close()

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
	}))
	defer site.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     site.URL,
		AllowedURLs: site.URL,
		UserAgent:   "test",
		OutputFile:  t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	linkURL := external.URL + "/broken"
	c.processRendered(Link{SourcePage: site.URL, URL: linkURL, Follow: true})

	select {
	case res := <-c.resultCh:
		if res.statusCode != 404 {
			t.Errorf("status = %d; want 404", res.statusCode)
		}
		if res.brokenURL != linkURL {
			t.Errorf("brokenURL = %q; want %q", res.brokenURL, linkURL)
		}
	default:
		t.Error("expected a broken link result even though the URL is outside the allowed prefixes")
	}
}

func TestProcessLinkOutsideAllowedNotCrawled(t *testing.T) {
	// The external page is outside the allowed prefixes: it should still be
	// fetched and recorded, but its links must not be crawled.
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="/child">Child</a>`))
	}))
	defer external.Close()

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
	}))
	defer site.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     site.URL,
		AllowedURLs: site.URL,
		UserAgent:   "test",
		OutputFile:  t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	c.processRendered(Link{SourcePage: site.URL, URL: external.URL + "/", Follow: true})

	if _, ok := c.visited.Load(external.URL + "/child"); ok {
		t.Error("expected links on a page outside the allowed prefixes NOT to be crawled")
	}

	var mimeCount int64
	c.stats.mu.Lock()
	mimeCount = c.stats.resourcesByMime["text/html"]
	c.stats.mu.Unlock()
	if mimeCount != 1 {
		t.Errorf("expected the fetched external page to be recorded as visited text/html, got %d", mimeCount)
	}
}

func TestProcessLinkOutsideAllowedNotCheckedWhenNoExternal(t *testing.T) {
	// With -no-external, out-of-scope links must not be requested at all, so
	// the external server never sees a request and no result is recorded.
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("external server received a request despite -no-external")
	}))
	defer external.Close()

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
	}))
	defer site.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     site.URL,
		AllowedURLs: site.URL,
		NoExternal:  true,
		UserAgent:   "test",
		OutputFile:  t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	c.processRendered(Link{SourcePage: site.URL, URL: external.URL + "/broken", Follow: true})

	select {
	case res := <-c.resultCh:
		t.Errorf("expected no result for an out-of-scope link with -no-external, got %+v", res)
	default:
	}
}

func TestSanitizeLog(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"plain text", "plain text"},
		{"a\rb\nc\td\x00e", "a_b_c_d_e"},
		{"tab\there", "tab_here"},
	}
	for _, tt := range tests {
		if got := sanitizeLog(tt.in); got != tt.want {
			t.Errorf("sanitizeLog(%q) = %q; want %q", tt.in, got, tt.want)
		}
	}
}

func TestAtLinkLimit(t *testing.T) {
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:    "https://example.com",
		MaxLinks:   1,
		OutputFile: t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	if c.atLinkLimit() {
		t.Fatal("atLinkLimit() = true before reaching the limit")
	}
	if c.capLogged.Load() {
		t.Error("capLogged should not be set before reaching the limit")
	}

	c.visitedCount.Add(1)
	if !c.atLinkLimit() {
		t.Error("atLinkLimit() = false after reaching the limit")
	}
	if !c.capLogged.Load() {
		t.Error("capLogged should be set once the limit is reached")
	}
	if !c.atLinkLimit() {
		t.Error("atLinkLimit() = false when still at the limit")
	}
}

func TestSafeProcessRecoversPanic(t *testing.T) {
	c := &Crawler{
		cfg:      nil, // processRendered dereferences c.cfg.Verbose, forcing a panic.
		browser:  &browserRenderer{},
		stats:    NewStats(),
		resultCh: make(chan BrokenLink, 1),
	}

	c.safeProcess(Link{URL: "https://example.com/", Follow: true})

	select {
	case res := <-c.resultCh:
		if res.statusCode != errCodeProcessingPanic {
			t.Errorf("statusCode = %d; want %d", res.statusCode, errCodeProcessingPanic)
		}
		if res.errorMsg == "" {
			t.Error("expected a non-empty error message describing the panic")
		}
	default:
		t.Error("expected a broken-link result after panic recovery")
	}
}

// Chrome startup can fail (NewCrawler leaves browser nil in that case). Each
// link must then be reported as a failed request instead of being dropped or
// silently falling back to a plain HTTP check.
func TestProcessRenderedWithoutBrowserReportsFailure(t *testing.T) {
	c := &Crawler{
		stats:    NewStats(),
		resultCh: make(chan BrokenLink, 1),
	}

	c.processRendered(Link{URL: "https://example.com/", Follow: true})

	select {
	case res := <-c.resultCh:
		if res.statusCode != errCodeRequestFailed {
			t.Errorf("statusCode = %d; want %d", res.statusCode, errCodeRequestFailed)
		}
		if res.mimeType != "unknown" || !res.broken {
			t.Errorf("unexpected result: %+v", res)
		}
		if !strings.Contains(res.errorMsg, "chrome renderer not available") {
			t.Errorf("errorMsg = %q; want the renderer-unavailable message", res.errorMsg)
		}
	default:
		t.Error("expected a broken-link result when Chrome is unavailable")
	}
}

func TestProcessTooManyRequestsDecreasesRate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte("slow down"))
	}))
	defer server.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:    server.URL,
		UserAgent:  "test",
		OutputFile: t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Build the crawler manually so the auto-increase goroutine is not started,
	// keeping the rate assertions deterministic.
	c := &Crawler{
		ctx:     t.Context(),
		cfg:     cfg,
		browser: mustNewBrowser(t),
		rateLimiter: &RateLimiter{
			rate:        maxReqsPerSecond,
			initialRate: maxReqsPerSecond,
			stopCh:      make(chan struct{}),
		},
		stats:    NewStats(),
		resultCh: make(chan BrokenLink, 1),
		linkCh:   make(chan Link, 8),
		visited:  sync.Map{},
	}

	c.processRendered(Link{URL: server.URL, Follow: true})

	if got := c.rateLimiter.rate; got != maxReqsPerSecond-1 {
		t.Errorf("rate after 429 = %d; want %d", got, maxReqsPerSecond-1)
	}
}

func TestProcessTooManyRequestsWithLogAllEmitsVisitedNotBroken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte("slow down"))
	}))
	defer server.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:    server.URL,
		UserAgent:  "test",
		OutputFile: t.TempDir() + "/test.csv",
		LogAll:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	c.processRendered(Link{URL: server.URL, Follow: true})

	select {
	case res := <-c.resultCh:
		if res.broken {
			t.Fatalf("429 reported as broken: %+v", res)
		}
		if res.statusCode != ErrorCode(http.StatusTooManyRequests) {
			t.Errorf("statusCode = %d; want 429", res.statusCode)
		}
	case <-time.After(time.Second):
		t.Fatal("expected a visited result for 429 under -log-all")
	}

	// No broken-link error should have been recorded.
	if got := c.stats.totalErrors; got != 0 {
		t.Errorf("totalErrors = %d; want 0", got)
	}
}

func TestProcessTooManyRequestsIgnoresErrorPage(t *testing.T) {
	// A 429 challenge page is served as HTML and contains links of its own; none
	// of them belong to the crawled site and none may be enqueued.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `<html><body><a href="/enable-cookies">Enable cookies</a></body></html>`)
	}))
	defer server.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:    server.URL,
		UserAgent:  "test",
		OutputFile: t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}

	c := &Crawler{
		ctx:     t.Context(),
		cfg:     cfg,
		browser: mustNewBrowser(t),
		rateLimiter: &RateLimiter{
			rate:        maxReqsPerSecond,
			initialRate: maxReqsPerSecond,
			stopCh:      make(chan struct{}),
		},
		stats:    NewStats(),
		resultCh: make(chan BrokenLink, 1),
		linkCh:   make(chan Link, 8),
		visited:  sync.Map{},
	}

	c.processRendered(Link{URL: server.URL, Follow: true})

	if got := c.visitedCount.Load(); got != 0 {
		t.Errorf("links enqueued from 429 body = %d; want 0", got)
	}
	select {
	case res := <-c.resultCh:
		t.Errorf("unexpected broken-link result for 429: %+v", res)
	default:
	}
}

// A redirect we decline to follow is a scope decision, not a fault in the link:
// it must produce no CSV row, no MIME record, and no links parsed from the
// redirect body.
func TestProcessSkipsOutOfScopeRedirectSilently(t *testing.T) {
	// An HTML target on a host outside the allowed scope, reached only by
	// redirect. Its body is a full page of links that must not be crawled.
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<html><body><a href="/leaked">Should not be crawled</a></body></html>`)
	}))
	defer external.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, external.URL+"/landing", http.StatusFound)
	}))
	defer origin.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:    origin.URL,
		UserAgent:  "test",
		OutputFile: t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}

	c := mustNewCrawler(t, cfg)
	defer c.Close()

	c.processRendered(Link{URL: origin.URL, Follow: true})

	select {
	case res := <-c.resultCh:
		t.Errorf("out-of-scope redirect reported as broken link: %+v", res)
	default:
	}
	if got := c.visitedCount.Load(); got != 0 {
		t.Errorf("links enqueued from redirect body = %d; want 0", got)
	}
	if total := c.stats.totalErrors; total != 0 {
		t.Errorf("errors recorded for out-of-scope redirect = %d; want 0", total)
	}
	if mimes := c.stats.resourcesByMime; len(mimes) != 0 {
		t.Errorf("MIME records for out-of-scope redirect = %v; want none", mimes)
	}
}

// An aborted crawl must return promptly, report the cancellation, and still
// flush the rows collected before the abort. It must never hang: every queued
// link carries a WaitGroup count that has to be balanced for Run to finish.
func TestRunAbortsCleanlyOnCancellation(t *testing.T) {
	release := make(chan struct{})
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			for i := range 200 {
				fmt.Fprintf(w, `<a href="/page/%d">p%d</a>`, i, i)
			}
			return
		}
		hits.Add(1)
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	outputFile := t.TempDir() + "/aborted.csv"
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:    server.URL,
		UserAgent:  "test",
		Workers:    2,
		OutputFile: outputFile,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	rw, err := newResultWriter(outputFile)
	if err != nil {
		t.Fatal(err)
	}
	c := newCrawlerWithStore(ctx, cfg, rw, sharedTestBrowser, nil)

	// Cancel once the crawl is genuinely in flight.
	go func() {
		for hits.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()

	runErr := c.Run()
	close(release)

	if runErr == nil {
		t.Fatal("Run() = nil; want context.Canceled after an aborted crawl")
	}
	if !errors.Is(runErr, context.Canceled) {
		t.Errorf("Run() error = %v; want context.Canceled", runErr)
	}

	// The abort must drop the queued backlog instead of crawling through it:
	// the 200 discovered links are all enqueued up front, but only a handful
	// should ever have been requested.
	if got := hits.Load(); got >= 200 {
		t.Errorf("links requested = %d; want the backlog dropped, not crawled", got)
	}

	// Closing after an aborted run must not hang and must leave a readable CSV.
	c.Close()
	records, err := readCSV(outputFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) < 1 {
		t.Error("expected at least the header row after an aborted run")
	}
}

// Cancelling must not be recorded as a broken link: the requests that were cut
// short are our own doing, not faults in the crawled site.
func TestProcessAfterCancellationReportsNothing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:    server.URL,
		UserAgent:  "test",
		OutputFile: t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	rw, err := newResultWriter(cfg.OutputFile)
	if err != nil {
		t.Fatal(err)
	}
	c := newCrawlerWithStore(ctx, cfg, rw, sharedTestBrowser, nil)
	defer c.Close()

	c.processRendered(Link{URL: server.URL + "/missing", Follow: true})

	select {
	case res := <-c.resultCh:
		t.Errorf("cancelled request reported as broken link: %+v", res)
	default:
	}
	if total := c.stats.totalErrors; total != 0 {
		t.Errorf("errors recorded after cancellation = %d; want 0", total)
	}
}

// enqueueLink blocks while the queue is full. Cancelling must release it and
// undo the WaitGroup increment it already made, otherwise a producer parked
// mid-send keeps Run's wg.Wait from ever completing.
func TestEnqueueLinkUnblocksOnCancellation(t *testing.T) {
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:    "https://example.com",
		UserAgent:  "test",
		OutputFile: t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	rw, err := newResultWriter(cfg.OutputFile)
	if err != nil {
		t.Fatal(err)
	}
	c := newCrawlerWithStore(ctx, cfg, rw, sharedTestBrowser, nil)
	defer c.Close()

	// Fill the queue so the enqueue below has nowhere to go and must block.
	for range cap(c.linkCh) {
		c.linkCh <- Link{URL: "https://example.com/filler"}
	}

	enqueued := make(chan struct{})
	go func() {
		c.enqueueLink(Link{URL: "https://example.com/blocked", Follow: true})
		close(enqueued)
	}()

	select {
	case <-enqueued:
		t.Fatal("enqueueLink returned while the queue was full; the blocked-send path was not exercised")
	case <-time.After(100 * time.Millisecond):
	}

	cancel()

	select {
	case <-enqueued:
	case <-time.After(10 * time.Second):
		t.Fatal("enqueueLink did not return after cancellation")
	}

	// The WaitGroup increment made by the abandoned enqueue must have been
	// undone, or wg.Wait never returns.
	waited := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(10 * time.Second):
		t.Fatal("wg.Wait did not return: the abandoned enqueue leaked its WaitGroup count")
	}
}

func TestMimeType(t *testing.T) {
	c := &Crawler{}
	tests := []struct{ in, want string }{
		{"text/html", "text/html"},
		{"text/html; charset=utf-8", "text/html"},
		{"  application/json ; charset=utf-8 ", "application/json"},
		{"Text/HTML; Charset=UTF-8", "text/html"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := c.mimeType(tt.in); got != tt.want {
			t.Errorf("mimeType(%q) = %q; want %q", tt.in, got, tt.want)
		}
	}
}

func TestStatusMessage(t *testing.T) {
	tests := []struct {
		code ErrorCode
		want string
	}{
		{ErrorCode(http.StatusNotFound), "Not Found"},
		{errCodeNotFound, "Not Found"},
		{ErrorCode(http.StatusTeapot), "I'm a teapot"},
		{ErrorCode(9999), "HTTP status 9999"},
	}
	for _, tt := range tests {
		if got := statusMessage(tt.code); got != tt.want {
			t.Errorf("statusMessage(%d) = %q; want %q", tt.code, got, tt.want)
		}
	}
}

func TestEnqueueLinkDeduplicates(t *testing.T) {
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:    "https://example.com",
		OutputFile: t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	l := Link{URL: "https://example.com/page", Follow: true}
	c.enqueueLink(l)
	c.enqueueLink(l)

	if got := c.visitedCount.Load(); got != 1 {
		t.Errorf("visitedCount = %d; want 1 (duplicate must not be re-enqueued)", got)
	}
	<-c.linkCh
	select {
	case <-c.linkCh:
		t.Error("expected only one link on the channel")
	default:
	}
}

func TestEnqueueLinkWithoutContext(t *testing.T) {
	// A Crawler built directly without a context (as tests do) must not panic
	// while enqueueing; requestContext substitutes context.Background().
	c := &Crawler{
		cfg:    &Config{MaxLinks: 10},
		stats:  NewStats(),
		linkCh: make(chan Link, 1),
	}

	c.enqueueLink(Link{URL: "https://example.com/page", Follow: true})

	select {
	case l := <-c.linkCh:
		if l.URL != "https://example.com/page" {
			t.Errorf("enqueued URL = %q; want %q", l.URL, "https://example.com/page")
		}
	default:
		t.Error("expected the link to be enqueued")
	}
}

func TestEnqueueLinkStopsAtLimit(t *testing.T) {
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:    "https://example.com",
		MaxLinks:   1,
		OutputFile: t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	c.enqueueLink(Link{URL: "https://example.com/one", Follow: true})
	c.enqueueLink(Link{URL: "https://example.com/two", Follow: true})

	if got := c.visitedCount.Load(); got != 1 {
		t.Errorf("visitedCount = %d; want 1 (second link must be dropped at the limit)", got)
	}
	<-c.linkCh
	select {
	case <-c.linkCh:
		t.Error("expected only one link on the channel")
	default:
	}
}

func TestRunWithUnwritableSummaryFile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="/page1">Page 1</a>`))
	}))
	defer server.Close()

	outputFile := t.TempDir() + "/test_output.csv"
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     server.URL + "/",
		AllowedURLs: server.URL,
		MaxReqs:     1000,
		Workers:     2,
		UserAgent:   "test",
		OutputFile:  outputFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Point the summary CSV at an unwritable location so Run falls back to
	// printing the summary on stdout.
	cfg.SummaryFile = t.TempDir() + "/no/such/dir/summary.csv"

	c := mustNewCrawler(t, cfg)
	c.Run()
	c.Close()

	if _, err := os.Stat(outputFile); os.IsNotExist(err) {
		t.Error("output CSV should still be written even when the summary fails")
	}
}

func TestCrawlerCloseWithResultWriterError(t *testing.T) {
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:    "https://example.com",
		OutputFile: t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	rw, err := newResultWriter(cfg.OutputFile)
	if err != nil {
		t.Fatal(err)
	}

	c := &Crawler{
		cfg:         cfg,
		rateLimiter: NewRateLimiter(cfg.MaxReqs),
		resultW:     rw,
		stats:       NewStats(),
	}

	rw.mu.Lock()
	rw.err = errors.New("boom")
	rw.mu.Unlock()

	c.Close()
}

func TestIsAllowed(t *testing.T) {
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     "https://example.com",
		AllowedURLs: "https://example.com,https://sub.example.com",
		OutputFile:  t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()
	tests := []struct {
		url  string
		want bool
	}{
		{"https://example.com/page", true},
		{"https://example.com/", true},
		{"https://sub.example.com/path", true},
		{"https://other.com/", false},
		{"://malformed", false},
	}
	for _, tt := range tests {
		got := c.isAllowed(tt.url)
		if got != tt.want {
			t.Errorf("isAllowed(%q) = %v; want %v", tt.url, got, tt.want)
		}
	}
}

func TestIsAllowedWithExcluded(t *testing.T) {
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:      "https://example.com",
		AllowedURLs:  "https://example.com",
		ExcludedURLs: "https://example.com/excluded",
		OutputFile:   t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()
	tests := []struct {
		url  string
		want bool
	}{
		{"https://example.com/page", true},
		{"https://example.com/excluded/foo", false},
		{"https://example.com/excluded", false},
		{"https://other.com/page", false},
	}
	for _, tt := range tests {
		got := c.isAllowed(tt.url)
		if got != tt.want {
			t.Errorf("isAllowed(%q) = %v; want %v", tt.url, got, tt.want)
		}
	}
}

func TestIsAllowedRejectsLookAlikeHost(t *testing.T) {
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:      "https://example.com/guide/",
		AllowedURLs:  "https://example.com/guide/",
		ExcludedURLs: "https://example.com/guide/private/",
		OutputFile:   t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()
	tests := []struct {
		url  string
		want bool
	}{
		{"https://example.com/guide/", true},
		{"https://example.com/guide/page", true},
		{"https://example.com/guide2/", false},
		{"https://example.com.evil.com/guide/", false},
		{"http://example.com/guide/", false},
		{"https://sub.example.com/guide/", false},
		{"https://example.com/guide/private/", false},
		{"https://example.com/guide/privatex", true},
	}
	for _, tt := range tests {
		got := c.isAllowed(tt.url)
		if got != tt.want {
			t.Errorf("isAllowed(%q) = %v; want %v", tt.url, got, tt.want)
		}
	}
}

func TestReportError(t *testing.T) {
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:    "https://example.com",
		OutputFile: t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()

	link := Link{SourcePage: "src", URL: "https://example.com/broken", Follow: true}

	c.reportError(link, "text/html", 404, "")
	select {
	case res := <-c.resultCh:
		if res.sourcePage != "src" || res.brokenURL != "https://example.com/broken" || res.statusCode != 404 {
			t.Errorf("unexpected result: %+v", res)
		}
		if res.mimeType != "text/html" {
			t.Errorf("mimeType = %q; want %q", res.mimeType, "text/html")
		}
	default:
		t.Error("expected a result on the channel")
	}

	c.reportError(link, "", 0, "connection refused")
	select {
	case res := <-c.resultCh:
		if res.errorMsg != "connection refused" || res.statusCode != 0 {
			t.Errorf("unexpected result: %+v", res)
		}
		if res.mimeType != "unknown" {
			t.Errorf("mimeType = %q; want %q", res.mimeType, "unknown")
		}
	default:
		t.Error("expected a result on the channel")
	}
}

func TestRunCompletesWithFullWorkQueue(t *testing.T) {
	// Regression test for a producer/consumer deadlock: workers both consume
	// and produce on linkCh. With a tiny buffer and several workers, processing
	// each link inline can leave every worker blocked on a send with a full
	// buffer and no receiver left to drain it. Processing each link in its own
	// goroutine keeps a receiver always draining.
	const paths = 4
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		var b strings.Builder
		for i := range paths {
			fmt.Fprintf(&b, `<a href="/p%d">Page %d</a>`, i, i)
		}
		w.Write([]byte(b.String()))
	}))
	defer server.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:     server.URL + "/",
		AllowedURLs: server.URL,
		MaxReqs:     maxReqsPerSecond,
		Workers:     2,
		UserAgent:   "test",
		OutputFile:  t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mustNewCrawler(t, cfg)
	defer c.Close()
	c.linkCh = make(chan Link, 2) // small buffer forces send contention

	done := make(chan struct{})
	go func() {
		c.Run()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run deadlocked with a full link queue")
	}
}

// Concurrency must stay within the configured permit, however many links are
// queued: a slow server would otherwise see unbounded simultaneous requests.
func TestProcessConcurrencyIsBounded(t *testing.T) {
	const slow = 100 * time.Millisecond

	var inFlight, peak atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(slow)
		inFlight.Add(-1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:    server.URL,
		UserAgent:  "test",
		Workers:    2,
		MaxReqs:    20,
		OutputFile: t.TempDir() + "/test.csv",
	})
	if err != nil {
		t.Fatal(err)
	}

	c := mustNewCrawler(t, cfg)
	defer c.Close()

	const links = 60
	for i := range links {
		c.enqueueLink(Link{URL: fmt.Sprintf("%s/p%d", server.URL, i), Follow: true})
	}
	c.Run()

	limit := int32(cfg.Workers * inFlightPerWorker)
	if got := peak.Load(); got > limit {
		t.Errorf("peak concurrent requests = %d; want at most %d", got, limit)
	}
	if got := peak.Load(); got < 2 {
		t.Errorf("peak concurrent requests = %d; want real parallelism (>= 2)", got)
	}
}
