package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

func storedLifecycleCSV(t *testing.T, path string) [][]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r := csv.NewReader(strings.NewReader(strings.TrimPrefix(string(data), "\ufeff")))
	r.Comma = csvSeparator
	rows, err := r.ReadAll()
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return rows
}

func storedLifecycleHasRow(rows [][]string, fields ...string) bool {
	for _, row := range rows {
		if len(row) != len(fields) {
			continue
		}
		match := true
		for i, field := range fields {
			if field != "*" && row[i] != field {
				match = false
			}
		}
		if match {
			return true
		}
	}
	return false
}

func TestStoredLifecycleBlockedCancellation(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			blocked := make(chan struct{}, 1)
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				switch r.URL.Path {
				case "/":
					fmt.Fprint(w, `<html><body><a href="/missing">missing</a><a href="/blocked">blocked</a></body></html>`)
				case "/missing":
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `<html><body>missing</body></html>`)
				case "/blocked":
					select {
					case blocked <- struct{}{}:
					default:
					}
					select {
					case <-release:
					case <-r.Context().Done():
					}
				}
			}))
			defer server.Close()
			cfg := lifecycleConfig(t, server.URL+"/")
			cfg.ExcludedURLs = "/private"
			cfg, err := NewConfigWithOptions(cfg)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "crawl.sqlite")
			store, _, err := openCrawlStore(path, cfg)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			c := newCrawlerWithStore(ctx, cfg, nil, sharedTestBrowser, store)
			done := make(chan error, 1)
			started := false
			defer func() {
				cancel()
				close(release)
				if started {
					select {
					case <-done:
					case <-time.After(10 * time.Second):
						t.Error("crawl did not stop during cleanup")
						return
					}
				}
				if err := c.Close(); err != nil {
					t.Errorf("close crawler: %v", err)
				}
			}()
			const sentinel = "previous report\n"
			if existing {
				for _, name := range []string{cfg.OutputFile, cfg.SummaryFile} {
					if err := os.WriteFile(name, []byte(sentinel), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			started = true
			go func() { done <- c.Run() }()
			select {
			case <-blocked:
			case err := <-done:
				started = false
				t.Fatalf("crawl stopped before blocked request: %v", err)
			case <-ctx.Done():
				t.Fatal("blocked request not reached")
			}
			// Wait for the independent missing page to commit while the other fetch remains blocked.
			for storedTestScalar(t, store, "SELECT COUNT(*) FROM result_rows WHERE broken_url = ? AND status_code = 404", server.URL+"/missing") != 1 {
				select {
				case err := <-done:
					started = false
					t.Fatalf("crawl stopped while waiting for commit: %v", err)
				case <-ctx.Done():
					t.Fatal("missing page was not committed")
				case <-time.After(20 * time.Millisecond):
				}
			}
			for _, name := range []string{cfg.OutputFile, cfg.SummaryFile} {
				data, err := os.ReadFile(name)
				if existing && (err != nil || string(data) != sentinel) {
					t.Errorf("active crawl changed %s: %q, %v", name, data, err)
				} else if !existing && !errors.Is(err, os.ErrNotExist) {
					t.Errorf("active crawl created %s: %q, %v", name, data, err)
				}
			}
			if got := storedTestScalar(t, store, "SELECT COUNT(*) FROM work_items WHERE url = ? AND status = 'in_progress'", server.URL+"/blocked"); got != 1 {
				t.Fatalf("blocked in-progress work = %d, want 1", got)
			}
			cancel()
			var runErr error
			select {
			case runErr = <-done:
				started = false
			case <-time.After(10 * time.Second):
				t.Fatal("crawl did not stop after cancellation")
			}
			if !errors.Is(runErr, context.Canceled) {
				t.Fatalf("Run error = %v, want cancellation", runErr)
			}
			if got := storedTestScalar(t, store, "SELECT COUNT(*) FROM work_items WHERE url = ? AND status = 'pending' AND attempts = 1", server.URL+"/blocked"); got != 1 {
				t.Errorf("retryable blocked work = %d, want 1", got)
			}
			if got := storedTestScalar(t, store, "SELECT COUNT(*) FROM result_rows WHERE broken_url = ?", server.URL+"/blocked"); got != 0 {
				t.Errorf("uncommitted blocked results = %d, want 0", got)
			}
			if err := finishCrawl(ctx, c, false, runErr); !errors.Is(err, context.Canceled) {
				t.Fatalf("finishCrawl error = %v, want cancellation", err)
			}
			rows := storedLifecycleCSV(t, cfg.OutputFile)
			if !storedLifecycleHasRow(rows, "*", "*", "*", "*", server.URL+"/missing", "404", "*", "*") {
				t.Errorf("committed missing result not exported: %v", rows)
			}
			if storedLifecycleHasRow(rows, "*", "*", "*", "*", server.URL+"/blocked", "*", "*", "*") {
				t.Errorf("blocked result exported: %v", rows)
			}
			summary := storedLifecycleCSV(t, cfg.SummaryFile)
			if !storedLifecycleHasRow(summary, "", "Errors by status code", "404", "1") || !storedLifecycleHasRow(summary, "", "Total errors", "", "1") {
				t.Errorf("summary does not contain committed error: %v", summary)
			}
			store, resumed, err := openCrawlStore(path, cfg)
			if err != nil || !resumed {
				t.Fatalf("reopen after cancellation: resumed=%v, error=%v", resumed, err)
			}
			defer store.Close()
			complete, err := store.crawlComplete(context.Background())
			if err != nil || complete {
				t.Errorf("interrupted crawl complete = %v, %v", complete, err)
			}
			work, err := store.claimWork(context.Background())
			if err != nil || work == nil || work.Link.URL != server.URL+"/blocked" || work.Attempts != 2 {
				t.Errorf("retry claim = %#v, %v", work, err)
			}
		})
	}
}

func TestStoredLifecycleBrowserLossLeavesWorkPendingAndResumable(t *testing.T) {
	var requests atomic.Int32
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, "<html><body>resumed</body></html>")
	}))
	defer server.Close()

	cfg := lifecycleConfig(t, server.URL+"/")
	path := filepath.Join(t.TempDir(), "crawl.sqlite")
	store, _, err := openCrawlStore(path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	renderer, err := newBrowserRenderer(ctx, "", false, 1, false, "", chromedp.NoSandbox)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	renderer.wait = 0
	defer renderer.Close()
	crawler := newCrawlerWithStore(ctx, cfg, nil, renderer, store)
	done := make(chan error, 1)
	go func() { done <- crawler.Run() }()
	select {
	case <-started:
	case err := <-done:
		_ = crawler.Close()
		t.Fatalf("crawl stopped before its first request: %v", err)
	case <-ctx.Done():
		_ = crawler.Close()
		t.Fatal("first request was not reached")
	}

	renderer.Close()
	var runErr error
	select {
	case runErr = <-done:
	case <-ctx.Done():
		_ = crawler.Close()
		t.Fatal("crawl did not stop after Chrome closed")
	}
	if runErr == nil || !strings.Contains(runErr.Error(), "browser connection lost") {
		t.Fatalf("Run() error = %v, want browser connection loss", runErr)
	}
	complete, err := store.crawlComplete(context.Background())
	if err != nil || complete {
		t.Fatalf("crawl complete after browser loss = %v, %v", complete, err)
	}
	if got := storedTestScalar(t, store, "SELECT COUNT(*) FROM work_items WHERE status = 'pending'"); got != 1 {
		t.Fatalf("pending work after browser loss = %d, want 1", got)
	}
	if got := storedTestScalar(t, store, "SELECT COUNT(*) FROM result_rows"); got != 0 {
		t.Fatalf("results committed after browser loss = %d, want 0", got)
	}
	if err := crawler.Close(); err != nil {
		t.Fatal(err)
	}

	store, resumed, err := openCrawlStore(path, cfg)
	if err != nil || !resumed {
		t.Fatalf("reopen after browser loss: resumed=%v, error=%v", resumed, err)
	}
	renderer, err = newBrowserRenderer(ctx, "", false, 1, false, "", chromedp.NoSandbox)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	renderer.wait = 0
	defer renderer.Close()
	crawler = newCrawlerWithStore(ctx, cfg, nil, renderer, store)
	defer crawler.Close()
	if err := crawler.Run(); err != nil {
		t.Fatalf("resumed crawl: %v", err)
	}
	complete, err = store.crawlComplete(context.Background())
	if err != nil || !complete {
		t.Fatalf("crawl complete after resume = %v, %v", complete, err)
	}
	if got := storedTestScalar(t, store, "SELECT COUNT(*) FROM work_items WHERE status = 'completed'"); got != 1 {
		t.Fatalf("completed work after resume = %d, want 1", got)
	}
}

func TestStoredLifecycleCompletedRerunWithoutChrome(t *testing.T) {
	dir := os.Getenv("STORED_LIFECYCLE_DIR")
	if dir != "" {
		t.Setenv("PATH", "")
		cfg, err := NewConfigWithOptions(&Config{BaseURL: "http://example.test/", ExcludedURLs: os.Getenv("STORED_LIFECYCLE_EXCLUDED"), OutputFile: filepath.Join(dir, "results.csv"), Workers: 2, MaxReqs: 20})
		if err != nil {
			t.Fatal(err)
		}
		c := NewCrawler(context.Background(), cfg, nil)
		defer c.Close()
		if c.storeErr != nil || c.browser != nil || c.browserErr != nil {
			t.Fatalf("completed startup: store error=%v, browser=%v, browser error=%v", c.storeErr, c.browser, c.browserErr)
		}
		if err := c.Run(); err != nil {
			t.Fatal(err)
		}
		if err := finishCrawl(context.Background(), c, false, nil); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, excluded := range []string{"/private", ""} {
		t.Run(fmt.Sprintf("excluded=%q", excluded), func(t *testing.T) {
			storedLifecycleCompletedRerun(t, excluded)
		})
	}
}

func storedLifecycleCompletedRerun(t *testing.T, excluded string) {
	t.Helper()
	dir := t.TempDir()
	cfg, err := NewConfigWithOptions(&Config{BaseURL: "http://example.test/", ExcludedURLs: excluded, OutputFile: filepath.Join(dir, "results.csv"), Workers: 2, MaxReqs: 20})
	if err != nil {
		t.Fatal(err)
	}
	dbName, err := defaultCrawlDatabasePath(cfg.BaseURL)
	if err != nil {
		t.Fatal(err)
	}
	store, _, err := openCrawlStore(filepath.Join(dir, dbName), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if _, err := store.admitLink(ctx, Link{URL: cfg.BaseURL, Follow: true}); err != nil {
		t.Fatal(err)
	}
	work, err := store.claimWork(ctx)
	if err != nil || work == nil {
		t.Fatalf("claim: %#v, %v", work, err)
	}
	_, err = store.commitWork(ctx, work.ID, nil, []BrokenLink{{brokenURL: cfg.BaseURL, statusCode: 404, broken: true}}, []crawlStatDelta{{Metric: "errors_total", Value: 1}, {Metric: "error_status", Key: "404", Value: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.setCrawlComplete(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmdCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, exe, "-test.run=^TestStoredLifecycleCompletedRerunWithoutChrome$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "STORED_LIFECYCLE_DIR="+dir, "STORED_LIFECYCLE_EXCLUDED="+excluded)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("completed rerun: %v\n%s", err, output)
	}
	rows := storedLifecycleCSV(t, cfg.OutputFile)
	if !storedLifecycleHasRow(rows, "*", "*", "*", "*", cfg.BaseURL, "404", "*", "*") {
		t.Errorf("completed result not exported: %v", rows)
	}
	summary := storedLifecycleCSV(t, cfg.SummaryFile)
	if !storedLifecycleHasRow(summary, "", "Total errors", "", "1") {
		t.Errorf("completed summary not exported: %v", summary)
	}
	store, resumed, err := openCrawlStore(filepath.Join(dir, dbName), cfg)
	if err != nil || !resumed {
		t.Fatalf("reopen after completed rerun: resumed=%v, error=%v", resumed, err)
	}
	defer store.Close()
	if got := storedTestScalar(t, store, "SELECT COUNT(*) FROM result_rows"); got != 1 {
		t.Errorf("result rows after rerun = %d, want 1", got)
	}
	if got := storedTestScalar(t, store, "SELECT COUNT(*) FROM work_items WHERE status = 'completed' AND attempts = 1"); got != 1 {
		t.Errorf("completed work after rerun = %d, want 1", got)
	}
}

func TestStoredLifecycleHardCrashRecovery(t *testing.T) {
	if dir := os.Getenv("STORED_LIFECYCLE_CRASH_DIR"); dir != "" {
		storedLifecycleCrashChild(t, dir)
		return
	}

	dir := t.TempDir()
	cfg, err := NewConfigWithOptions(&Config{BaseURL: "http://example.test/", ExcludedURLs: "/private", OutputFile: filepath.Join(dir, "results.csv"), Workers: 2, MaxReqs: 20})
	if err != nil {
		t.Fatal(err)
	}
	const sentinel = "previous report\n"
	for _, name := range []string{cfg.OutputFile, cfg.SummaryFile} {
		if err := os.WriteFile(name, []byte(sentinel), 0600); err != nil {
			t.Fatal(err)
		}
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestStoredLifecycleHardCrashRecovery$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "STORED_LIFECYCLE_CRASH_DIR="+dir)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			<-done
		}
		_ = stdin.Close()
	}()
	ready := filepath.Join(dir, "ready")
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			waited = true
			t.Fatalf("child exited before readiness: %v\n%s", err, output.String())
		case <-ctx.Done():
			t.Fatal("timed out waiting for child readiness")
		case <-time.After(20 * time.Millisecond):
		}
	}
	path := filepath.Join(dir, "crawl.sqlite")
	if lockedStore, _, err := openCrawlStore(path, cfg); err == nil {
		_ = lockedStore.Close()
		t.Fatal("database was not locked while child was running")
	} else if !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("opening locked database: %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill child: %v", err)
	}
	select {
	case err := <-done:
		waited = true
		if err == nil {
			t.Fatalf("killed child exited successfully\n%s", output.String())
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for killed child")
	}
	for _, name := range []string{cfg.OutputFile, cfg.SummaryFile} {
		data, err := os.ReadFile(name)
		if err != nil || string(data) != sentinel {
			t.Errorf("crash changed %s: %q, %v", name, data, err)
		}
	}

	store, resumed, err := openCrawlStore(path, cfg)
	if err != nil || !resumed {
		t.Fatalf("reopen after crash: resumed=%v, error=%v", resumed, err)
	}
	defer store.Close()
	if got := storedTestScalar(t, store, "SELECT COUNT(*) FROM work_items WHERE url = ? AND status = 'pending' AND attempts = 1", cfg.BaseURL+"retry"); got != 1 {
		t.Fatalf("recovered pending work = %d, want 1", got)
	}
	work, err := store.claimWork(ctx)
	if err != nil || work == nil || work.Link.URL != cfg.BaseURL+"retry" || work.Attempts != 2 {
		t.Fatalf("retry claim = %#v, %v", work, err)
	}
	if _, err := store.commitWork(ctx, work.ID, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.setCrawlComplete(ctx); err != nil {
		t.Fatal(err)
	}
	if got := storedTestScalar(t, store, "SELECT COUNT(*) FROM result_rows WHERE broken_url = ? AND status_code = 404", cfg.BaseURL); got != 1 {
		t.Errorf("committed result count = %d, want 1", got)
	}
	if got := storedTestScalar(t, store, "SELECT COUNT(*) FROM work_items WHERE status = 'completed'"); got != 2 {
		t.Errorf("completed work count = %d, want 2", got)
	}
	if err := exportCrawlReports(ctx, store, cfg, io.Discard); err != nil {
		t.Fatal(err)
	}
	rows := storedLifecycleCSV(t, cfg.OutputFile)
	count := 0
	for _, row := range rows {
		if len(row) == 8 && row[4] == cfg.BaseURL && row[5] == "404" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("exported committed result count = %d, want 1: %v", count, rows)
	}
	if summary := storedLifecycleCSV(t, cfg.SummaryFile); !storedLifecycleHasRow(summary, "", "Total errors", "", "1") {
		t.Errorf("summary does not contain committed error: %v", summary)
	}
}

func storedLifecycleCrashChild(t *testing.T, dir string) {
	t.Helper()
	sharedTestBrowser.Close()
	cfg, err := NewConfigWithOptions(&Config{BaseURL: "http://example.test/", ExcludedURLs: "/private", OutputFile: filepath.Join(dir, "results.csv"), Workers: 2, MaxReqs: 20})
	if err != nil {
		t.Fatal(err)
	}
	store, resumed, err := openCrawlStore(filepath.Join(dir, "crawl.sqlite"), cfg)
	if err != nil || resumed {
		t.Fatalf("open new database: resumed=%v, error=%v", resumed, err)
	}
	ctx := context.Background()
	if admission, err := store.admitLink(ctx, Link{URL: cfg.BaseURL, Follow: true}); err != nil || admission != admissionAccepted {
		t.Fatalf("admit initial work: %v, %v", admission, err)
	}
	work, err := store.claimWork(ctx)
	if err != nil || work == nil || work.Link.URL != cfg.BaseURL || work.Attempts != 1 {
		t.Fatalf("claim initial work: %#v, %v", work, err)
	}
	admissions, err := store.commitWork(ctx, work.ID, []Link{{URL: cfg.BaseURL + "retry", Follow: true}}, []BrokenLink{{brokenURL: cfg.BaseURL, statusCode: 404, broken: true}}, []crawlStatDelta{{Metric: "errors_total", Value: 1}, {Metric: "error_status", Key: "404", Value: 1}})
	if err != nil || len(admissions) != 1 || admissions[0] != admissionAccepted {
		t.Fatalf("commit initial work: %v, %v", admissions, err)
	}
	work, err = store.claimWork(ctx)
	if err != nil || work == nil || work.Link.URL != cfg.BaseURL+"retry" || work.Attempts != 1 {
		t.Fatalf("claim interrupted work: %#v, %v", work, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ready"), []byte("ready"), 0600); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	runtime.KeepAlive(store)
	t.Fatal("child was not killed while blocked")
}
