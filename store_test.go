package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newStoreTestConfig(t *testing.T, maxLinks int) *Config {
	t.Helper()
	cfg, err := NewConfigWithOptions(&Config{
		BaseURL:      "https://example.com/start",
		AllowedURLs:  "/,https://example.com/extra",
		ExcludedURLs: "/private",
		UserAgent:    "store-test",
		MaxReqs:      10,
		Workers:      2,
		MaxLinks:     maxLinks,
		RenderTabs:   2,
		OutputFile:   filepath.Join(t.TempDir(), "results.csv"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestCrawlStoreInitializesReopensAndRecoversWork(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "crawl.sqlite")
	cfg := newStoreTestConfig(t, 10)

	store, resumed, err := openCrawlStore(path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if resumed {
		t.Fatal("new database reported as resumed")
	}
	var version int
	if err := store.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != crawlStoreSchemaVersion {
		t.Fatalf("schema version = %d, want %d", version, crawlStoreSchemaVersion)
	}
	allowed, err := readScopeRules(ctx, store.db, "allowed")
	if err != nil {
		t.Fatal(err)
	}
	if len(allowed) != 2 || allowed[0] != "https://example.com/" || allowed[1] != "https://example.com/extra" {
		t.Fatalf("saved allowed scope = %#v", allowed)
	}

	link := Link{
		URL:        "https://example.com/start",
		Follow:     true,
		LinkName:   "Start",
		SourcePage: "https://example.com/",
		Selector:   "main > a",
		Group:      "docs",
	}
	if result, err := store.admitLink(ctx, link); err != nil || result != admissionAccepted {
		t.Fatalf("admit initial link = %v, %v; want accepted", result, err)
	}
	work, err := store.claimWork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if work == nil || work.Attempts != 1 || work.Link != link {
		t.Fatalf("claimed work = %#v, want the original link with attempt 1", work)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, resumed, err = openCrawlStore(path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !resumed {
		t.Fatal("existing database was not reported as resumed")
	}
	defer store.Close()
	work, err = store.claimWork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if work == nil || work.Attempts != 2 || work.Link != link {
		t.Fatalf("recovered work = %#v, want original link with attempt 2", work)
	}
	if err := store.completeWork(ctx, work.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.setCrawlComplete(ctx); err != nil {
		t.Fatal(err)
	}
	complete, err := store.crawlComplete(ctx)
	if err != nil || !complete {
		t.Fatalf("crawlComplete = %v, %v; want true", complete, err)
	}
	counts, err := store.counts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts != (workCounts{Completed: 1}) {
		t.Fatalf("work counts = %#v, want one completed job", counts)
	}
}

func TestCrawlStoreRejectsIncompatibleSettingsWithoutChangingSavedState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crawl.sqlite")
	cfg := newStoreTestConfig(t, 10)
	store, _, err := openCrawlStore(path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	changedOutput := *cfg
	changedOutput.OutputFile = filepath.Join(t.TempDir(), "different.csv")
	changedOutput.Verbose = !cfg.Verbose
	store, resumed, err := openCrawlStore(path, &changedOutput)
	if err != nil {
		t.Fatalf("presentation-only changes should be compatible: %v", err)
	}
	if !resumed {
		t.Fatal("existing database was not reported as resumed")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	changedLimit := *cfg
	changedLimit.MaxLinks++
	if _, _, err := openCrawlStore(path, &changedLimit); err == nil || !strings.Contains(err.Error(), "max links") {
		t.Fatalf("changed max link setting error = %v, want actionable incompatibility", err)
	}

	store, _, err = openCrawlStore(path, cfg)
	if err != nil {
		t.Fatalf("saved store was damaged after rejected settings: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCrawlStoreAdmissionLimitsPromotionAndConcurrency(t *testing.T) {
	ctx := context.Background()
	cfg := newStoreTestConfig(t, 2)
	store, _, err := openCrawlStore(filepath.Join(t.TempDir(), "crawl.sqlite"), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	asset := Link{URL: "https://example.com/asset.png", SourcePage: "https://example.com/first", LinkName: "asset", Selector: "img", Group: "media"}
	const duplicates = 24
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make(chan linkAdmission, duplicates)
	errs := make(chan error, duplicates)
	for range duplicates {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			result, err := store.admitLink(ctx, asset)
			if err != nil {
				errs <- err
				return
			}
			results <- result
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	accepted := 0
	for result := range results {
		if result == admissionAccepted {
			accepted++
		} else if result != admissionDuplicate {
			t.Errorf("duplicate asset admission = %v, want duplicate", result)
		}
	}
	if accepted != 1 {
		t.Fatalf("concurrent asset admissions accepted %d times, want exactly once", accepted)
	}

	second := Link{URL: "https://example.com/second.png"}
	if result, err := store.admitLink(ctx, second); err != nil || result != admissionAccepted {
		t.Fatalf("admit second URL = %v, %v; want accepted", result, err)
	}
	if result, err := store.admitLink(ctx, Link{URL: "https://example.com/over-limit"}); err != nil || result != admissionLimitReached {
		t.Fatalf("admit over-limit URL = %v, %v; want limit reached", result, err)
	}

	page := asset
	page.Follow = true
	page.SourcePage = "https://example.com/page"
	page.LinkName = "Page"
	page.Group = "pages"
	if result, err := store.admitLink(ctx, page); err != nil || result != admissionPromoted {
		t.Fatalf("promote asset at link limit = %v, %v; want promoted", result, err)
	}
	if result, err := store.admitLink(ctx, page); err != nil || result != admissionDuplicate {
		t.Fatalf("repeat page admission = %v, %v; want duplicate", result, err)
	}

	var admissionCount, workCount int
	if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM url_admissions").Scan(&admissionCount); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM work_items").Scan(&workCount); err != nil {
		t.Fatal(err)
	}
	if admissionCount != 2 || workCount != 3 {
		t.Fatalf("admissions/work items = %d/%d, want 2/3", admissionCount, workCount)
	}

	foundPromotedPage := false
	for range workCount {
		work, err := store.claimWork(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if work == nil {
			t.Fatal("expected pending work")
		}
		if work.Link.URL == page.URL && work.Link.Follow {
			foundPromotedPage = work.Link.SourcePage == page.SourcePage && work.Link.Group == page.Group && work.Link.LinkName == page.LinkName
		}
	}
	if !foundPromotedPage {
		t.Fatal("claimed work did not preserve promoted page context")
	}
}

func TestCrawlStoreExclusiveOwnershipAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crawl.sqlite")
	cfg := newStoreTestConfig(t, 10)
	first, _, err := openCrawlStore(path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := openCrawlStore(path, cfg); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("second open error = %v, want exclusive ownership error", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Errorf("database permissions = %04o, want 0600", got)
	}
	info, err = os.Stat(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Errorf("lock permissions = %04o, want 0600", got)
	}

	second, resumed, err := openCrawlStore(path, cfg)
	if err != nil {
		t.Fatalf("open after lock release: %v", err)
	}
	if !resumed {
		t.Fatal("reopened database was not reported as resumed")
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultCrawlDatabasePathUsesSafeReadablePrefixAndHash(t *testing.T) {
	first, err := defaultCrawlDatabasePath("https://alice:secret@example.com/docs/v1.2?token=private")
	if err != nil {
		t.Fatal(err)
	}
	second, err := defaultCrawlDatabasePath("https://example.com/docs/v1.2?token=another")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(first, "example-com-docs-v1-2-") {
		t.Errorf("database filename = %q, want safe host/path prefix", first)
	}
	if strings.Contains(first, "alice") || strings.Contains(first, "secret") || strings.Contains(first, "private") {
		t.Errorf("database filename exposed URL credentials or query values: %q", first)
	}
	if first == second {
		t.Errorf("distinct full URLs produced colliding database name %q", first)
	}
	if filepath.Base(first) != first || filepath.Ext(first) != ".sqlite" {
		t.Errorf("database name is not a current-directory .sqlite filename: %q", first)
	}
}

func TestCrawlStoreRejectsUnknownSchemaWithoutResetting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crawl.sqlite")
	cfg := newStoreTestConfig(t, 10)
	store, _, err := openCrawlStore(path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openCrawlStore(path, cfg); err == nil || !strings.Contains(err.Error(), "unsupported crawl database schema version 99") {
		t.Fatalf("unknown schema error = %v", err)
	}

	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 99 {
		t.Fatalf("schema version after failed open = %d, want 99", version)
	}
}

func TestCrawlStoreRejectsMissingSchemaInsteadOfCreatingOverIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE user_data (value TEXT)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if _, _, err := openCrawlStore(path, newStoreTestConfig(t, 10)); err == nil || !strings.Contains(err.Error(), "unrecognized schema") {
		t.Fatalf("unrecognized schema error = %v", err)
	}
}

func TestCrawlStoreSchemaContainsDurableOutcomeAndStatisticsTables(t *testing.T) {
	store, _, err := openCrawlStore(filepath.Join(t.TempDir(), "crawl.sqlite"), newStoreTestConfig(t, 10))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	rows, err := store.db.Query("SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"crawl_config", "scope_rules", "url_admissions", "work_items", "result_rows", "crawl_stats"} {
		found := false
		for _, name := range names {
			if name == required {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("schema is missing %q table (found %v)", required, names)
		}
	}
}

func TestCrawlStoreErrorFormattingDoesNotLeakURLCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crawl.sqlite")
	cfg := newStoreTestConfig(t, 10)
	store, _, err := openCrawlStore(path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	changed := *cfg
	changed.BaseURL = "https://alice:secret@example.com/other"
	_, _, err = openCrawlStore(path, &changed)
	if err == nil {
		t.Fatal("changed base URL unexpectedly matched saved configuration")
	}
	if strings.Contains(err.Error(), "alice") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("configuration error exposed URL credentials: %v", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprint("base url")) {
		t.Fatalf("configuration error = %v, want changed setting name", err)
	}
}
