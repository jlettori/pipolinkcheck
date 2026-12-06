package main

import (
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

// exportCrawlReports exports one consistent database snapshot to staged CSV files.
func exportCrawlReports(ctx context.Context, store *crawlStore, cfg *Config, stdout io.Writer) error {
	if store == nil || store.db == nil || cfg == nil || stdout == nil {
		return errors.New("crawl store, configuration and stdout are required")
	}
	if cfg.OutputFile == "" || cfg.SummaryFile == "" {
		return errors.New("result and summary paths are required")
	}
	if err := validateReportPaths(store.path, cfg.OutputFile, cfg.SummaryFile); err != nil {
		return err
	}

	result, err := os.CreateTemp(filepath.Dir(cfg.OutputFile), ".crawl-result-*.tmp")
	if err != nil {
		return fmt.Errorf("create staged result: %w", err)
	}
	defer os.Remove(result.Name())
	defer result.Close()
	summary, err := os.CreateTemp(filepath.Dir(cfg.SummaryFile), ".crawl-summary-*.tmp")
	if err != nil {
		return fmt.Errorf("create staged summary: %w", err)
	}
	defer os.Remove(summary.Name())
	defer summary.Close()

	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin report snapshot: %w", err)
	}
	defer tx.Rollback()
	if err := writeSnapshotResults(ctx, tx, result); err != nil {
		return err
	}
	stats, err := readSnapshotStats(ctx, tx)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("finish report snapshot: %w", err)
	}
	if err := result.Close(); err != nil {
		return fmt.Errorf("close staged result: %w", err)
	}
	if err := stats.PrintCSV(summary); err != nil {
		return fmt.Errorf("write staged summary: %w", err)
	}
	if err := summary.Close(); err != nil {
		return fmt.Errorf("close staged summary: %w", err)
	}
	if err := stats.PrintCSV(stdout); err != nil {
		return fmt.Errorf("write summary to stdout: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(result.Name(), cfg.OutputFile); err != nil {
		return fmt.Errorf("publish result: %w", err)
	}
	if err := os.Rename(summary.Name(), cfg.SummaryFile); err != nil {
		return fmt.Errorf("publish summary: %w", err)
	}
	return nil
}

func writeSnapshotResults(ctx context.Context, tx *sql.Tx, out io.Writer) error {
	rows, err := tx.QueryContext(ctx, `SELECT mime_type, source_page, link_name, selector, broken_url, status_code, error_message, group_name FROM result_rows ORDER BY id`)
	if err != nil {
		return fmt.Errorf("read result rows: %w", err)
	}
	defer rows.Close()
	if _, err := out.Write([]byte{0xef, 0xbb, 0xbf}); err != nil {
		return fmt.Errorf("write result BOM: %w", err)
	}
	w := csv.NewWriter(out)
	w.Comma = csvSeparator
	if err := w.Write([]string{"MIME Type", "Source Page", "Link Name", "Selector", "Link", "Status Code", "Error message", "Group"}); err != nil {
		return fmt.Errorf("write result header: %w", err)
	}
	for rows.Next() {
		var mime, source, name, selector, link, message, group string
		var status int
		if err := rows.Scan(&mime, &source, &name, &selector, &link, &status, &message, &group); err != nil {
			return fmt.Errorf("read result row: %w", err)
		}
		if err := w.Write([]string{sanitizeCSVCell(mime), sanitizeCSVCell(source), sanitizeCSVCell(name), sanitizeCSVCell(selector), sanitizeCSVCell(link), strconv.Itoa(status), sanitizeCSVCell(message), sanitizeCSVCell(group)}); err != nil {
			return fmt.Errorf("write result row: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read result rows: %w", err)
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return fmt.Errorf("flush result rows: %w", err)
	}
	return nil
}

func readSnapshotStats(ctx context.Context, tx *sql.Tx) (*Stats, error) {
	rows, err := tx.QueryContext(ctx, "SELECT group_name, metric, key, value FROM crawl_stats")
	if err != nil {
		return nil, fmt.Errorf("read crawl statistics: %w", err)
	}
	defer rows.Close()
	stats := NewStats()
	for rows.Next() {
		var group, metric, key string
		var value int64
		if err := rows.Scan(&group, &metric, &key, &value); err != nil {
			return nil, fmt.Errorf("read crawl statistic: %w", err)
		}
		bucket := stats.For(group)
		switch metric {
		case "links":
			bucket.linksEnqueued += value
		case "mime":
			bucket.resourcesByMime[key] += value
		case "error_mime":
			bucket.errorsByMime[key] += value
		case "error_status":
			code, err := strconv.Atoi(key)
			if err != nil {
				return nil, fmt.Errorf("invalid status statistic key %q: %w", key, err)
			}
			bucket.errorsByStatus[ErrorCode(code)] += value
		case "errors_total":
			bucket.totalErrors += value
		default:
			return nil, fmt.Errorf("unknown crawl statistic %q", metric)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read crawl statistics: %w", err)
	}
	return stats, nil
}

// reportPath resolves parent-directory aliases as well as existing file aliases.
func reportPath(path string) (string, os.FileInfo, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", nil, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", nil, err
	}
	resolved := filepath.Join(parent, filepath.Base(abs))
	info, err := os.Stat(resolved)
	if errors.Is(err, os.ErrNotExist) {
		return resolved, nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	target, err := filepath.EvalSymlinks(resolved)
	if err != nil {
		return "", nil, err
	}
	return target, info, nil
}

func validateReportPaths(database, output, summary string) error {
	paths := []string{output, summary}
	if database != "" {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal", ".lock"} {
			paths = append(paths, database+suffix)
		}
		if resolved, err := filepath.EvalSymlinks(database); err == nil && resolved != database {
			for _, suffix := range []string{"-wal", "-shm", "-journal", ".lock"} {
				paths = append(paths, resolved+suffix)
			}
		}
	}
	type pathInfo struct {
		name string
		info os.FileInfo
	}
	checked := make([]pathInfo, 0, len(paths))
	for _, path := range paths {
		name, info, err := reportPath(path)
		if err != nil {
			return fmt.Errorf("resolve report path %q: %w", path, err)
		}
		checked = append(checked, pathInfo{name, info})
	}
	for i := 0; i < 2; i++ {
		for j := i + 1; j < len(checked); j++ {
			if checked[i].name == checked[j].name || checked[i].info != nil && checked[j].info != nil && os.SameFile(checked[i].info, checked[j].info) {
				return fmt.Errorf("report path %q conflicts with %q", paths[i], paths[j])
			}
		}
	}
	return nil
}
