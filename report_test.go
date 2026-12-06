package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func reportFixture(t *testing.T) (*crawlStore, *Config) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "crawl.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, query := range []string{
		`PRAGMA journal_mode=WAL`,
		`CREATE TABLE result_rows (id INTEGER PRIMARY KEY, mime_type TEXT, source_page TEXT, link_name TEXT, selector TEXT, broken_url TEXT, status_code INTEGER, error_message TEXT, group_name TEXT)`,
		`CREATE TABLE crawl_stats (group_name TEXT, metric TEXT, key TEXT, value INTEGER)`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	return &crawlStore{db: db, path: path}, &Config{OutputFile: filepath.Join(dir, "results.csv"), SummaryFile: filepath.Join(dir, "summary.csv")}
}

func reportExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func reportRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestExportCrawlReportsOutput(t *testing.T) {
	store, cfg := reportFixture(t)
	reportExec(t, store.db, `INSERT INTO result_rows VALUES (2,'text/plain','page','normal','a','https://two',200,'','z'), (1,'text/html','+page','semi;"quoted"',?,'-url',404,?,'=group')`, "a\nb", "bad\tmessage")
	for _, row := range []struct {
		group, metric, key string
		value              int
	}{
		{"", "links", "", 9}, {"", "mime", "text/html", 3}, {"", "mime", "application/json", 2},
		{"z", "links", "", 4}, {"z", "error_mime", "text/html", 2}, {"z", "error_status", "404", 2}, {"z", "error_status", "1002", 1}, {"z", "errors_total", "", 3},
		{"=group", "mime", "+formula", 7}, {"=group", "links", "", 1},
	} {
		reportExec(t, store.db, `INSERT INTO crawl_stats VALUES (?,?,?,?)`, row.group, row.metric, row.key, row.value)
	}
	var stdout bytes.Buffer
	if err := exportCrawlReports(context.Background(), store, cfg, &stdout); err != nil {
		t.Fatal(err)
	}
	wantResult := "\ufeffMIME Type;Source Page;Link Name;Selector;Link;Status Code;Error message;Group\n" +
		"text/html;'+page;\"semi;\"\"quoted\"\"\";ab;'-url;404;bad message;'=group\n" +
		"text/plain;page;normal;a;https://two;200;;z\n"
	if got := reportRead(t, cfg.OutputFile); got != wantResult {
		t.Errorf("results:\n%q\nwant:\n%q", got, wantResult)
	}
	wantSummary := "Group;Section;Key;Count\n" +
		";Links enqueued;;9\n;Visited resources;application/json;2\n;Visited resources;text/html;3\n;Total errors;;0\n" +
		"'=group;Links enqueued;;1\n'=group;Visited resources;'+formula;7\n'=group;Total errors;;0\n" +
		"z;Links enqueued;;4\nz;Errors by MIME type;text/html;2\nz;Errors by status code;404;2\nz;Errors by status code;1002;1\nz;Total errors;;3\n"
	if got := reportRead(t, cfg.SummaryFile); got != wantSummary {
		t.Errorf("summary:\n%q\nwant:\n%q", got, wantSummary)
	}
	if stdout.String() != wantSummary {
		t.Errorf("stdout = %q", stdout.String())
	}
	var count int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM crawl_stats").Scan(&count); err != nil || count != 10 {
		t.Fatalf("statistics changed: count=%d error=%v", count, err)
	}
}

type reportErrorWriter struct{ err error }

func (w reportErrorWriter) Write([]byte) (int, error) { return 0, w.err }

func TestExportCrawlReportsFailuresAndRetry(t *testing.T) {
	store, cfg := reportFixture(t)
	for _, path := range []string{cfg.OutputFile, cfg.SummaryFile} {
		if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	injected := errors.New("stdout failure")
	if err := exportCrawlReports(context.Background(), store, cfg, reportErrorWriter{injected}); !errors.Is(err, injected) {
		t.Fatalf("stdout error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := exportCrawlReports(ctx, store, cfg, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation error = %v", err)
	}
	reportExec(t, store.db, `INSERT INTO crawl_stats VALUES ('','error_status','invalid',1)`)
	if err := exportCrawlReports(context.Background(), store, cfg, io.Discard); err == nil {
		t.Fatal("invalid status accepted")
	}
	reportExec(t, store.db, `DELETE FROM crawl_stats`)
	reportExec(t, store.db, `ALTER TABLE crawl_stats RENAME TO inaccessible_stats`)
	if err := exportCrawlReports(context.Background(), store, cfg, io.Discard); err == nil {
		t.Fatal("missing statistics table accepted")
	}
	reportExec(t, store.db, `ALTER TABLE inaccessible_stats RENAME TO crawl_stats`)
	bad := *cfg
	bad.SummaryFile = filepath.Join(filepath.Dir(cfg.SummaryFile), "missing", "summary.csv")
	if err := exportCrawlReports(context.Background(), store, &bad, io.Discard); err == nil {
		t.Fatal("missing summary directory accepted")
	}
	for _, path := range []string{cfg.OutputFile, cfg.SummaryFile} {
		if got := reportRead(t, path); got != "old" {
			t.Errorf("%s changed on failure: %q", path, got)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(cfg.OutputFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".crawl-") {
			t.Errorf("temporary file left behind: %s", entry.Name())
		}
	}
	if err := exportCrawlReports(context.Background(), store, cfg, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := reportRead(t, cfg.SummaryFile); got != "Group;Section;Key;Count\n;Links enqueued;;0\n;Total errors;;0\n" {
		t.Errorf("empty summary = %q", got)
	}
	if got := reportRead(t, cfg.OutputFile); got != "\ufeffMIME Type;Source Page;Link Name;Selector;Link;Status Code;Error message;Group\n" {
		t.Errorf("empty results = %q", got)
	}
}

func TestReportResultWriteFailure(t *testing.T) {
	store, _ := reportFixture(t)
	tx, err := store.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	injected := errors.New("result write failure")
	if err := writeSnapshotResults(context.Background(), tx, reportErrorWriter{injected}); !errors.Is(err, injected) {
		t.Fatalf("result write error = %v", err)
	}
}

func TestExportCrawlReportsPathCollisions(t *testing.T) {
	store, cfg := reportFixture(t)
	dir := filepath.Dir(store.path)
	alias := filepath.Join(dir, "db-alias")
	if err := os.Link(store.path, alias); err != nil {
		t.Fatal(err)
	}
	aliasDir := filepath.Join(dir, "alias-dir")
	if err := os.Symlink(dir, aliasDir); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{store.path, store.path + "-wal", store.path + "-shm", store.path + "-journal", store.path + ".lock", alias, filepath.Join(aliasDir, "crawl.sqlite"), cfg.SummaryFile} {
		for _, result := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/result=%v", filepath.Base(path), result), func(t *testing.T) {
				candidate := *cfg
				if result {
					candidate.OutputFile = path
				} else {
					candidate.SummaryFile = path
					if path == cfg.SummaryFile {
						candidate.SummaryFile = cfg.OutputFile
					}
				}
				if err := exportCrawlReports(context.Background(), store, &candidate, io.Discard); err == nil {
					t.Fatalf("collision accepted: %+v", candidate)
				}
			})
		}
	}
	if err := store.db.Ping(); err != nil {
		t.Fatalf("database damaged: %v", err)
	}
}

type reportSnapshotWriter struct {
	bytes.Buffer
	update func() error
	err    error
}

func (w *reportSnapshotWriter) Write(p []byte) (int, error) {
	if w.update != nil {
		w.err = w.update()
		w.update = nil
		if w.err != nil {
			return 0, w.err
		}
	}
	return w.Buffer.Write(p)
}

func TestReportReadTransactionSnapshot(t *testing.T) {
	store, _ := reportFixture(t)
	reportExec(t, store.db, `INSERT INTO result_rows VALUES (1,'old','','','','',200,'','')`)
	reportExec(t, store.db, `INSERT INTO crawl_stats VALUES ('','links','',1)`)
	tx, err := store.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	w := &reportSnapshotWriter{update: func() error {
		writer, err := store.db.Begin()
		if err != nil {
			return err
		}
		defer writer.Rollback()
		if _, err := writer.Exec(`INSERT INTO result_rows VALUES (2,'new','','','','',200,'','')`); err != nil {
			return err
		}
		if _, err := writer.Exec(`UPDATE crawl_stats SET value=2`); err != nil {
			return err
		}
		return writer.Commit()
	}}
	if err := writeSnapshotResults(context.Background(), tx, w); err != nil {
		t.Fatal(err)
	}
	stats, err := readSnapshotStats(context.Background(), tx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(w.String(), "new") || stats.snapshot().links != 1 {
		t.Fatalf("inconsistent snapshot: %q, links %d", w.String(), stats.snapshot().links)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := store.db.QueryRow(`SELECT value FROM crawl_stats`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("concurrent update = %d, %v", count, err)
	}
}
