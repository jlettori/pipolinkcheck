package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func storedTestScalar(t *testing.T, store *crawlStore, query string, args ...any) int {
	t.Helper()
	var value int
	if err := store.db.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestStoredCommitRollbackAndRecovery(t *testing.T) {
	for _, recovery := range []string{"retry", "reopen"} {
		t.Run(recovery, func(t *testing.T) {
			ctx := context.Background()
			cfg := newStoreTestConfig(t, 3)
			path := filepath.Join(t.TempDir(), "crawl.sqlite")
			store, _, err := openCrawlStore(path, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.Close() }()

			parent := Link{URL: cfg.BaseURL, Follow: true, Group: "docs"}
			asset := Link{URL: "https://example.com/asset", Group: "docs"}
			for _, link := range []Link{parent, asset} {
				if admission, err := store.admitLink(ctx, link); err != nil || admission != admissionAccepted {
					t.Fatalf("admit %s: %v, %v", link.URL, admission, err)
				}
			}
			work, err := store.claimWork(ctx)
			if err != nil || work == nil {
				t.Fatalf("claim parent: %#v, %v", work, err)
			}
			promoted := asset
			promoted.Follow = true
			discoveries := []Link{promoted, {URL: "https://example.com/new", Group: "docs"}, {URL: "https://example.com/over-limit"}}
			results := []BrokenLink{{brokenURL: parent.URL, statusCode: 404, errorMsg: "missing", group: "docs", broken: true}}
			stats := []crawlStatDelta{{Group: "docs", Metric: "errors_total", Value: 1}}
			if _, err := store.db.Exec(`CREATE TRIGGER fail_completion BEFORE UPDATE OF status ON work_items
				WHEN NEW.status = 'completed' BEGIN SELECT RAISE(ABORT, 'injected completion failure'); END`); err != nil {
				t.Fatal(err)
			}
			if _, err := store.commitWork(ctx, work.ID, discoveries, results, stats); err == nil || !strings.Contains(err.Error(), "injected completion failure") {
				t.Fatalf("commit error = %v, want injected failure", err)
			}
			for query, want := range map[string]int{
				"SELECT COUNT(*) FROM url_admissions":                                           2,
				"SELECT COUNT(*) FROM url_admissions WHERE follow_admitted = 1":                 1,
				"SELECT COUNT(*) FROM work_items":                                               2,
				"SELECT COUNT(*) FROM work_items WHERE status = 'in_progress'":                  1,
				"SELECT COUNT(*) FROM result_rows":                                              0,
				"SELECT COALESCE(SUM(value), 0) FROM crawl_stats WHERE metric = 'links'":        2,
				"SELECT COALESCE(SUM(value), 0) FROM crawl_stats WHERE metric = 'errors_total'": 0,
			} {
				if got := storedTestScalar(t, store, query); got != want {
					t.Errorf("after rollback %s = %d, want %d", query, got, want)
				}
			}
			if _, err := store.db.Exec("DROP TRIGGER fail_completion"); err != nil {
				t.Fatal(err)
			}
			if recovery == "retry" {
				if err := store.retryWork(ctx, work.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				var resumed bool
				store, resumed, err = openCrawlStore(path, cfg)
				if err != nil || !resumed {
					t.Fatalf("reopen: resumed=%v, error=%v", resumed, err)
				}
			}
			retried, err := store.claimWork(ctx)
			if err != nil || retried == nil || retried.ID != work.ID || retried.Attempts != 2 || retried.Link != parent {
				t.Fatalf("reclaimed work = %#v, %v", retried, err)
			}
			admissions, err := store.commitWork(ctx, retried.ID, discoveries, results, stats)
			if err != nil {
				t.Fatal(err)
			}
			if len(admissions) != 3 || admissions[0] != admissionPromoted || admissions[1] != admissionAccepted || admissions[2] != admissionLimitReached {
				t.Fatalf("admissions = %v", admissions)
			}
			if _, err := store.commitWork(ctx, retried.ID, discoveries, results, stats); err == nil {
				t.Fatal("committing completed work succeeded")
			}
			for query, want := range map[string]int{
				"SELECT COUNT(*) FROM url_admissions":                                                        3,
				"SELECT COUNT(*) FROM work_items":                                                            4,
				"SELECT COUNT(*) FROM work_items WHERE status = 'completed'":                                 1,
				"SELECT COUNT(*) FROM result_rows":                                                           1,
				"SELECT COUNT(*) FROM result_rows WHERE broken_url = ? AND status_code = 404 AND broken = 1": 1,
				"SELECT COALESCE(SUM(value), 0) FROM crawl_stats WHERE metric = 'links'":                     3,
				"SELECT COALESCE(SUM(value), 0) FROM crawl_stats WHERE metric = 'errors_total'":              1,
			} {
				var got int
				if strings.Contains(query, "broken_url = ?") {
					got = storedTestScalar(t, store, query, parent.URL)
				} else {
					got = storedTestScalar(t, store, query)
				}
				if got != want {
					t.Errorf("after retry %s = %d, want %d", query, got, want)
				}
			}
		})
	}
}

func TestStoredCrawlerRetryDiscoveryPromotionAndScope(t *testing.T) {
	var externalHits atomic.Int32
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		externalHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer external.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/":
			fmt.Fprintf(w, `<html><body><img src="/shared"><a href="/shared">shared</a><a href="/shared">duplicate</a><a href="/missing">missing</a><a href="/blocked">blocked</a><a href="%s/outside">external</a></body></html>`, external.URL)
		case "/shared":
			fmt.Fprint(w, `<html><body><a href="/child">child</a></body></html>`)
		case "/child":
			fmt.Fprint(w, `<html><body>child</body></html>`)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `<html><body>missing</body></html>`)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg, err := NewConfigWithOptions(&Config{BaseURL: server.URL + "/", AllowedURLs: "/", ExcludedURLs: "/blocked", NoExternal: true, LogAll: true, LogExcluded: true, MaxReqs: 20, Workers: 2, MaxLinks: 20, OutputFile: filepath.Join(t.TempDir(), "out.csv")})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "crawl.sqlite")
	store, _, err := openCrawlStore(path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER fail_completion BEFORE UPDATE OF status ON work_items
		WHEN NEW.status = 'completed' BEGIN SELECT RAISE(ABORT, 'injected crawler failure'); END`); err != nil {
		t.Fatal(err)
	}
	c := newCrawlerWithStore(ctx, cfg, nil, sharedTestBrowser, store)
	defer func() { _ = c.Close() }()
	if err := c.Run(); err == nil || !strings.Contains(err.Error(), "injected crawler failure") {
		t.Fatalf("first run error = %v, want injected failure", err)
	}
	if got := storedTestScalar(t, store, "SELECT COUNT(*) FROM work_items WHERE status = 'pending' AND attempts = 1"); got != 1 {
		t.Fatalf("retryable work after failure = %d, want 1", got)
	}
	for query, want := range map[string]int{
		"SELECT COUNT(*) FROM url_admissions":                                    1,
		"SELECT COUNT(*) FROM result_rows":                                       0,
		"SELECT COALESCE(SUM(value), 0) FROM crawl_stats WHERE metric = 'links'": 1,
		"SELECT COALESCE(SUM(value), 0) FROM crawl_stats WHERE metric = 'mime'":  0,
	} {
		if got := storedTestScalar(t, store, query); got != want {
			t.Errorf("failed run %s = %d, want %d", query, got, want)
		}
	}
	if _, err := store.db.Exec("DROP TRIGGER fail_completion"); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	store, resumed, err := openCrawlStore(path, cfg)
	if err != nil || !resumed {
		t.Fatalf("reopen: resumed=%v, error=%v", resumed, err)
	}
	c = newCrawlerWithStore(ctx, cfg, nil, sharedTestBrowser, store)
	if err := c.Run(); err != nil {
		t.Fatalf("resumed run: %v", err)
	}
	complete, err := store.crawlComplete(ctx)
	if err != nil || !complete {
		t.Fatalf("crawl complete = %v, %v", complete, err)
	}
	counts, err := store.counts(ctx)
	if err != nil || counts != (workCounts{Completed: 7}) {
		t.Fatalf("work counts = %+v, %v; want 7 completed", counts, err)
	}
	for _, check := range []struct {
		query string
		args  []any
		want  int
	}{
		{"SELECT COUNT(*) FROM url_admissions", nil, 6},
		{"SELECT COUNT(*) FROM work_items WHERE url = ? AND status = 'completed'", []any{server.URL + "/shared"}, 2},
		{"SELECT COUNT(*) FROM work_items WHERE url = ? AND attempts = 2", []any{cfg.BaseURL}, 1},
		{"SELECT COUNT(*) FROM work_items WHERE url = ? AND source_page = ?", []any{server.URL + "/child", server.URL + "/shared"}, 1},
		{"SELECT COUNT(*) FROM result_rows", nil, 6},
		{"SELECT COUNT(*) FROM result_rows WHERE broken_url = ? AND status_code = 404 AND broken = 1", []any{server.URL + "/missing"}, 1},
		{"SELECT COUNT(*) FROM result_rows WHERE broken_url = ? AND status_code = ?", []any{server.URL + "/blocked", int(errCodeExcluded)}, 1},
		{"SELECT COUNT(*) FROM result_rows WHERE broken_url = ?", []any{external.URL + "/outside"}, 0},
		{"SELECT COALESCE(SUM(value), 0) FROM crawl_stats WHERE metric = 'links'", nil, 6},
		{"SELECT COALESCE(SUM(value), 0) FROM crawl_stats WHERE metric = 'errors_total'", nil, 1},
		{"SELECT COALESCE(SUM(value), 0) FROM crawl_stats WHERE metric = 'mime'", nil, 4},
	} {
		if got := storedTestScalar(t, store, check.query, check.args...); got != check.want {
			t.Errorf("%s %v = %d, want %d", check.query, check.args, got, check.want)
		}
	}
	if got := externalHits.Load(); got != 0 {
		t.Errorf("external server received %d requests, want none", got)
	}
	if err := c.Run(); err != nil {
		t.Fatalf("run completed crawl: %v", err)
	}
	if got := storedTestScalar(t, store, "SELECT COUNT(*) FROM result_rows"); got != 6 {
		t.Errorf("result rows after rerun = %d, want 6", got)
	}
	for query, want := range map[string]int{
		"SELECT COUNT(*) FROM work_items WHERE attempts != 1":                           1,
		"SELECT COALESCE(SUM(value), 0) FROM crawl_stats WHERE metric = 'links'":        6,
		"SELECT COALESCE(SUM(value), 0) FROM crawl_stats WHERE metric = 'errors_total'": 1,
		"SELECT COALESCE(SUM(value), 0) FROM crawl_stats WHERE metric = 'mime'":         4,
	} {
		if got := storedTestScalar(t, store, query); got != want {
			t.Errorf("completed rerun %s = %d, want %d", query, got, want)
		}
	}
}
