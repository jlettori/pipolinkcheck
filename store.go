package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/gofrs/flock"
	_ "modernc.org/sqlite"
)

const crawlStoreSchemaVersion = 1

const (
	workPending    = "pending"
	workInProgress = "in_progress"
	workCompleted  = "completed"
)

type crawlStore struct {
	db       *sql.DB
	lock     *flock.Flock
	path     string
	maxLinks int
}

type crawlSettings struct {
	BaseURL       string `json:"base_url"`
	UserAgent     string `json:"user_agent"`
	MaxReqs       int    `json:"max_reqs"`
	Workers       int    `json:"workers"`
	MaxLinks      int    `json:"max_links"`
	GroupSelector string `json:"group_selector"`
	GroupRegex    string `json:"group_regex"`
	Soft404URL    string `json:"soft_404_url"`
	LogAll        bool   `json:"log_all"`
	LogExcluded   bool   `json:"log_excluded"`
	InsecureTLS   bool   `json:"insecure_tls"`
	NoExternal    bool   `json:"no_external"`
	RenderTabs    int    `json:"render_tabs"`
	ChromeProfile string `json:"chrome_profile"`
	Headed        bool   `json:"headed"`
}

type linkAdmission int

const (
	admissionDuplicate linkAdmission = iota
	admissionAccepted
	admissionPromoted
	admissionLimitReached
)

type crawlWork struct {
	ID       int64
	Link     Link
	Attempts int
}

type workCounts struct {
	Pending    int64
	InProgress int64
	Completed  int64
}

type crawlStatDelta struct {
	Group  string
	Metric string
	Key    string
	Value  int64
}

// defaultCrawlDatabasePath returns a readable, collision-resistant SQLite
// filename without including URL credentials or query values.
func defaultCrawlDatabasePath(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("derive crawl database filename: %w", err)
	}
	if u.Hostname() == "" {
		return "", errors.New("derive crawl database filename: base URL has no host")
	}

	prefix := u.Hostname()
	if port := u.Port(); port != "" {
		prefix += "-" + port
	}
	if path := strings.Trim(u.Path, "/"); path != "" {
		prefix += "-" + path
	}
	prefix = sanitizeDatabasePrefix(prefix)
	if prefix == "" {
		prefix = "crawl"
	}
	if len(prefix) > 80 {
		prefix = prefix[:80]
		prefix = strings.TrimRight(prefix, "-")
	}

	hash := sha256.Sum256([]byte(rawURL))
	return prefix + "-" + hex.EncodeToString(hash[:8]) + ".sqlite", nil
}

func sanitizeDatabasePrefix(value string) string {
	var builder strings.Builder
	builder.Grow(len(value))
	lastDash := false
	for _, r := range value {
		safe := unicode.IsLetter(r) && r < 128 || unicode.IsDigit(r) && r < 128 || r == '_'
		if safe {
			builder.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash {
			builder.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(builder.String(), "-")
}

// openCrawlStore opens a crawl database, validates its effective settings, and
// recovers any work interrupted while it was in progress. The returned bool is
// true when an existing store was reopened.
func openCrawlStore(path string, cfg *Config) (*crawlStore, bool, error) {
	if cfg == nil {
		return nil, false, errors.New("crawl configuration is required")
	}

	configCopy := *cfg
	normalized, err := NewConfigWithOptions(&configCopy)
	if err != nil {
		return nil, false, fmt.Errorf("invalid crawl configuration: %w", err)
	}
	settings := settingsFromConfig(normalized)
	allowed := scopeStrings(normalized.allowedURL)
	excluded := scopeStrings(normalized.excludedURL)

	if path == "" {
		path, err = defaultCrawlDatabasePath(normalized.BaseURL)
		if err != nil {
			return nil, false, err
		}
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, false, fmt.Errorf("resolve crawl database path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, false, fmt.Errorf("create crawl database directory: %w", err)
	}

	lockPath := path + ".lock"
	lock := flock.New(lockPath)
	locked, err := lock.TryLock()
	if err != nil {
		return nil, false, fmt.Errorf("lock crawl database: %w", err)
	}
	if !locked {
		return nil, false, fmt.Errorf("crawl database is already in use: %s", path)
	}
	cleanupLock := true
	defer func() {
		if cleanupLock {
			_ = lock.Unlock()
		}
	}()
	if err := os.Chmod(lockPath, 0600); err != nil {
		return nil, false, fmt.Errorf("restrict crawl database lock permissions: %w", err)
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false, fmt.Errorf("create crawl database: %w", err)
	}
	if err := file.Chmod(0600); err != nil {
		_ = file.Close()
		return nil, false, fmt.Errorf("restrict crawl database permissions: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, false, fmt.Errorf("close crawl database file: %w", err)
	}

	dbURL := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(5000)")
	query.Add("_pragma", "journal_mode(WAL)")
	query.Add("_pragma", "synchronous(FULL)")
	query.Add("_pragma", "foreign_keys(1)")
	dbURL.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", dbURL.String())
	if err != nil {
		return nil, false, fmt.Errorf("open crawl database: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	store := &crawlStore{db: db, lock: lock, path: path, maxLinks: normalized.MaxLinks}
	cleanupLock = false
	closeStoreOnError := true
	defer func() {
		if closeStoreOnError {
			_ = store.Close()
		}
	}()

	ctx := context.Background()
	if err := db.PingContext(ctx); err != nil {
		return nil, false, fmt.Errorf("connect to crawl database: %w", err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA busy_timeout = 5000"); err != nil {
		return nil, false, fmt.Errorf("configure crawl database busy timeout: %w", err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode = WAL"); err != nil {
		return nil, false, fmt.Errorf("enable crawl database WAL mode: %w", err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA synchronous = FULL"); err != nil {
		return nil, false, fmt.Errorf("configure crawl database durability: %w", err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		return nil, false, fmt.Errorf("enable crawl database foreign keys: %w", err)
	}

	resumed, err := store.initialize(ctx, settings, allowed, excluded)
	if err != nil {
		return nil, false, err
	}
	if err := restrictSQLiteFilePermissions(path); err != nil {
		return nil, false, err
	}
	closeStoreOnError = false
	cleanupLock = false
	return store, resumed, nil
}

func settingsFromConfig(cfg *Config) crawlSettings {
	settings := crawlSettings{
		BaseURL:       cfg.BaseURL,
		UserAgent:     cfg.UserAgent,
		MaxReqs:       cfg.MaxReqs,
		Workers:       cfg.Workers,
		MaxLinks:      cfg.MaxLinks,
		GroupSelector: cfg.GroupSelector,
		GroupRegex:    cfg.GroupRegex,
		LogAll:        cfg.LogAll,
		LogExcluded:   cfg.LogExcluded,
		InsecureTLS:   cfg.InsecureTLS,
		NoExternal:    cfg.NoExternal,
		RenderTabs:    cfg.RenderTabs,
		ChromeProfile: cfg.ChromeProfile,
		Headed:        cfg.Headed,
	}
	if cfg.soft404URL != nil {
		settings.Soft404URL = cfg.soft404URL.String()
	}
	return settings
}

func scopeStrings(scopes []url.URL) []string {
	values := make([]string, len(scopes))
	for i := range scopes {
		values[i] = scopes[i].String()
	}
	return values
}

func (s *crawlStore) initialize(ctx context.Context, settings crawlSettings, allowed, excluded []string) (bool, error) {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return false, fmt.Errorf("read crawl database schema version: %w", err)
	}
	if version == 0 {
		var tableCount int
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'").Scan(&tableCount); err != nil {
			return false, fmt.Errorf("inspect crawl database schema: %w", err)
		}
		if tableCount != 0 {
			return false, errors.New("crawl database contains an unrecognized schema; refusing to overwrite it")
		}
		if err := s.createSchema(ctx, settings, allowed, excluded); err != nil {
			return false, err
		}
		return false, nil
	}
	if version != crawlStoreSchemaVersion {
		return false, fmt.Errorf("unsupported crawl database schema version %d (supported: %d); refusing to modify saved data", version, crawlStoreSchemaVersion)
	}

	var storedJSON string
	if err := s.db.QueryRowContext(ctx, "SELECT settings_json FROM crawl_config WHERE id = 1").Scan(&storedJSON); err != nil {
		return false, fmt.Errorf("read saved crawl configuration: %w", err)
	}
	var stored crawlSettings
	if err := json.Unmarshal([]byte(storedJSON), &stored); err != nil {
		return false, fmt.Errorf("decode saved crawl configuration: %w", err)
	}
	if differences := settingsDifferences(stored, settings); len(differences) != 0 {
		return false, fmt.Errorf("crawl database is incompatible with the current effective settings (%s); rerun with matching settings or remove %s and its SQLite sidecars to start a fresh crawl", strings.Join(differences, ", "), s.path)
	}
	storedAllowed, err := readScopeRules(ctx, s.db, "allowed")
	if err != nil {
		return false, err
	}
	storedExcluded, err := readScopeRules(ctx, s.db, "excluded")
	if err != nil {
		return false, err
	}
	if !slices.Equal(storedAllowed, allowed) {
		return false, fmt.Errorf("crawl database allowed URL prefixes differ from the current configuration; rerun with matching settings or remove %s and its SQLite sidecars to start a fresh crawl", s.path)
	}
	if !slices.Equal(storedExcluded, excluded) {
		return false, fmt.Errorf("crawl database excluded URL prefixes differ from the current configuration; rerun with matching settings or remove %s and its SQLite sidecars to start a fresh crawl", s.path)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin crawl recovery transaction: %w", err)
	}
	result, err := tx.ExecContext(ctx, "UPDATE work_items SET status = ?, updated_at = ? WHERE status = ?", workPending, time.Now().UnixNano(), workInProgress)
	if err != nil {
		_ = tx.Rollback()
		return false, fmt.Errorf("recover interrupted crawl work: %w", err)
	}
	recovered, err := result.RowsAffected()
	if err != nil {
		_ = tx.Rollback()
		return false, fmt.Errorf("check recovered crawl work: %w", err)
	}
	if recovered > 0 {
		if _, err := tx.ExecContext(ctx, "UPDATE crawl_meta SET value = '0' WHERE key = 'completed'"); err != nil {
			_ = tx.Rollback()
			return false, fmt.Errorf("mark recovered crawl incomplete: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit crawl recovery: %w", err)
	}
	return true, nil
}

func (s *crawlStore) createSchema(ctx context.Context, settings crawlSettings, allowed, excluded []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin crawl database initialization: %w", err)
	}
	rollback := func(err error) error {
		_ = tx.Rollback()
		return err
	}
	statements := []string{
		`CREATE TABLE crawl_config (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			settings_json TEXT NOT NULL
		)`,
		`CREATE TABLE scope_rules (
			kind TEXT NOT NULL CHECK (kind IN ('allowed', 'excluded')),
			ordinal INTEGER NOT NULL,
			prefix TEXT NOT NULL,
			PRIMARY KEY (kind, ordinal)
		)`,
		`CREATE TABLE crawl_meta (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`CREATE TABLE url_admissions (
			url TEXT PRIMARY KEY,
			follow_admitted INTEGER NOT NULL CHECK (follow_admitted IN (0, 1)),
			created_at INTEGER NOT NULL
		)`,
		`CREATE TABLE work_items (
			id INTEGER PRIMARY KEY,
			url TEXT NOT NULL,
			follow INTEGER NOT NULL CHECK (follow IN (0, 1)),
			source_page TEXT NOT NULL,
			link_name TEXT NOT NULL,
			selector TEXT NOT NULL,
			group_name TEXT NOT NULL,
			status TEXT NOT NULL CHECK (status IN ('pending', 'in_progress', 'completed')),
			attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			UNIQUE (url, follow)
		)`,
		`CREATE INDEX work_items_status_id ON work_items(status, id)`,
		`CREATE TABLE result_rows (
			id INTEGER PRIMARY KEY,
			work_id INTEGER NOT NULL REFERENCES work_items(id) ON DELETE CASCADE,
			event_key TEXT NOT NULL,
			mime_type TEXT NOT NULL,
			source_page TEXT NOT NULL,
			link_name TEXT NOT NULL,
			selector TEXT NOT NULL,
			broken_url TEXT NOT NULL,
			status_code INTEGER NOT NULL,
			error_message TEXT NOT NULL,
			group_name TEXT NOT NULL,
			broken INTEGER NOT NULL CHECK (broken IN (0, 1)),
			created_at INTEGER NOT NULL,
			UNIQUE (work_id, event_key)
		)`,
		`CREATE TABLE crawl_stats (
			group_name TEXT NOT NULL,
			metric TEXT NOT NULL,
			key TEXT NOT NULL,
			value INTEGER NOT NULL CHECK (value >= 0),
			PRIMARY KEY (group_name, metric, key)
		)`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return rollback(fmt.Errorf("create crawl database schema: %w", err))
		}
	}
	settingsJSON, err := json.Marshal(settings)
	if err != nil {
		return rollback(fmt.Errorf("serialize crawl settings: %w", err))
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO crawl_config (id, settings_json) VALUES (1, ?)", string(settingsJSON)); err != nil {
		return rollback(fmt.Errorf("save crawl settings: %w", err))
	}
	if err := insertScopeRules(ctx, tx, "allowed", allowed); err != nil {
		return rollback(err)
	}
	if err := insertScopeRules(ctx, tx, "excluded", excluded); err != nil {
		return rollback(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO crawl_meta (key, value) VALUES ('completed', '0')"); err != nil {
		return rollback(fmt.Errorf("initialize crawl status: %w", err))
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", crawlStoreSchemaVersion)); err != nil {
		return rollback(fmt.Errorf("set crawl database schema version: %w", err))
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit crawl database initialization: %w", err)
	}
	return nil
}

func insertScopeRules(ctx context.Context, tx *sql.Tx, kind string, prefixes []string) error {
	for i, prefix := range prefixes {
		if _, err := tx.ExecContext(ctx, "INSERT INTO scope_rules (kind, ordinal, prefix) VALUES (?, ?, ?)", kind, i, prefix); err != nil {
			return fmt.Errorf("save %s URL scope: %w", kind, err)
		}
	}
	return nil
}

func readScopeRules(ctx context.Context, db *sql.DB, kind string) ([]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT prefix FROM scope_rules WHERE kind = ? ORDER BY ordinal", kind)
	if err != nil {
		return nil, fmt.Errorf("read saved %s URL scope: %w", kind, err)
	}
	defer rows.Close()

	var prefixes []string
	for rows.Next() {
		var prefix string
		if err := rows.Scan(&prefix); err != nil {
			return nil, fmt.Errorf("read saved %s URL scope: %w", kind, err)
		}
		prefixes = append(prefixes, prefix)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read saved %s URL scope: %w", kind, err)
	}
	return prefixes, nil
}

func settingsDifferences(saved, current crawlSettings) []string {
	savedValue := reflect.ValueOf(saved)
	currentValue := reflect.ValueOf(current)
	settingsType := savedValue.Type()
	var differences []string
	for i := 0; i < savedValue.NumField(); i++ {
		if reflect.DeepEqual(savedValue.Field(i).Interface(), currentValue.Field(i).Interface()) {
			continue
		}
		name := settingsType.Field(i).Tag.Get("json")
		if name == "" {
			name = settingsType.Field(i).Name
		}
		differences = append(differences, strings.ReplaceAll(name, "_", " "))
	}
	return differences
}

func restrictSQLiteFilePermissions(path string) error {
	for _, candidate := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(candidate, 0600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("restrict crawl database file permissions: %w", err)
		}
	}
	return nil
}

func (s *crawlStore) Close() error {
	if s == nil {
		return nil
	}
	var closeErr error
	if s.db != nil {
		closeErr = s.db.Close()
		s.db = nil
	}
	var unlockErr error
	if s.lock != nil {
		unlockErr = s.lock.Unlock()
		s.lock = nil
	}
	return errors.Join(closeErr, unlockErr)
}

func (s *crawlStore) admitLink(ctx context.Context, link Link) (linkAdmission, error) {
	if link.URL == "" {
		return admissionDuplicate, errors.New("cannot admit a link with an empty URL")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return admissionDuplicate, fmt.Errorf("begin link admission: %w", err)
	}

	var followAdmitted int
	err = tx.QueryRowContext(ctx, "SELECT follow_admitted FROM url_admissions WHERE url = ?", link.URL).Scan(&followAdmitted)
	if err == nil {
		if followAdmitted != 0 || !link.Follow {
			_ = tx.Rollback()
			return admissionDuplicate, nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE url_admissions SET follow_admitted = 1 WHERE url = ?", link.URL); err != nil {
			_ = tx.Rollback()
			return admissionDuplicate, fmt.Errorf("promote admitted asset to page: %w", err)
		}
		if err := insertWorkItem(ctx, tx, link); err != nil {
			_ = tx.Rollback()
			return admissionDuplicate, err
		}
		if err := tx.Commit(); err != nil {
			return admissionDuplicate, fmt.Errorf("commit page promotion: %w", err)
		}
		return admissionPromoted, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return admissionDuplicate, fmt.Errorf("check URL admission: %w", err)
	}

	var admitted int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM url_admissions").Scan(&admitted); err != nil {
		_ = tx.Rollback()
		return admissionDuplicate, fmt.Errorf("count admitted URLs: %w", err)
	}
	if admitted >= s.maxLinks {
		_ = tx.Rollback()
		return admissionLimitReached, nil
	}
	follow := 0
	if link.Follow {
		follow = 1
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO url_admissions (url, follow_admitted, created_at) VALUES (?, ?, ?)", link.URL, follow, time.Now().UnixNano()); err != nil {
		_ = tx.Rollback()
		return admissionDuplicate, fmt.Errorf("save URL admission: %w", err)
	}
	if err := insertWorkItem(ctx, tx, link); err != nil {
		_ = tx.Rollback()
		return admissionDuplicate, err
	}
	if err := incrementCrawlStat(ctx, tx, crawlStatDelta{Group: link.Group, Metric: "links", Value: 1}); err != nil {
		_ = tx.Rollback()
		return admissionDuplicate, err
	}
	if err := tx.Commit(); err != nil {
		return admissionDuplicate, fmt.Errorf("commit URL admission: %w", err)
	}
	return admissionAccepted, nil
}

// commitWork atomically records one completed item's discoveries, outcomes and
// statistic changes. A failed transaction leaves the work item in progress so
// startup recovery can retry it without duplicating committed events.
func (s *crawlStore) commitWork(ctx context.Context, workID int64, discoveries []Link, results []BrokenLink, stats []crawlStatDelta) ([]linkAdmission, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin crawl work commit: %w", err)
	}
	rollback := func(err error) ([]linkAdmission, error) {
		_ = tx.Rollback()
		return nil, err
	}
	var status string
	if err := tx.QueryRowContext(ctx, "SELECT status FROM work_items WHERE id = ?", workID).Scan(&status); err != nil {
		return rollback(fmt.Errorf("check crawl work before commit: %w", err))
	}
	if status != workInProgress {
		return rollback(fmt.Errorf("cannot commit crawl work %d: status is %q", workID, status))
	}

	admissions := make([]linkAdmission, len(discoveries))
	for i, link := range discoveries {
		admission, err := admitLinkTx(ctx, tx, s.maxLinks, link)
		if err != nil {
			return rollback(err)
		}
		admissions[i] = admission
	}
	for _, stat := range stats {
		if err := incrementCrawlStat(ctx, tx, stat); err != nil {
			return rollback(err)
		}
	}
	for i, result := range results {
		broken := 0
		if result.broken {
			broken = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO result_rows
			(work_id, event_key, mime_type, source_page, link_name, selector, broken_url, status_code, error_message, group_name, broken, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			workID, fmt.Sprint(i), result.mimeType, result.sourcePage, result.linkName, result.selector,
			result.brokenURL, int(result.statusCode), result.errorMsg, result.group, broken, time.Now().UnixNano()); err != nil {
			return rollback(fmt.Errorf("save crawl result event: %w", err))
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE crawl_meta SET value = '0' WHERE key = 'completed'"); err != nil {
		return rollback(fmt.Errorf("mark crawl as incomplete: %w", err))
	}
	updated, err := tx.ExecContext(ctx, "UPDATE work_items SET status = ?, updated_at = ? WHERE id = ? AND status = ?", workCompleted, time.Now().UnixNano(), workID, workInProgress)
	if err != nil {
		return rollback(fmt.Errorf("complete crawl work: %w", err))
	}
	rowsAffected, err := updated.RowsAffected()
	if err != nil {
		return rollback(fmt.Errorf("check completed crawl work: %w", err))
	}
	if rowsAffected != 1 {
		return rollback(fmt.Errorf("cannot complete crawl work %d: it is not in progress", workID))
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit crawl work and outcomes: %w", err)
	}
	return admissions, nil
}

func admitLinkTx(ctx context.Context, tx *sql.Tx, maxLinks int, link Link) (linkAdmission, error) {
	if link.URL == "" {
		return admissionDuplicate, errors.New("cannot admit a link with an empty URL")
	}
	var followAdmitted int
	err := tx.QueryRowContext(ctx, "SELECT follow_admitted FROM url_admissions WHERE url = ?", link.URL).Scan(&followAdmitted)
	if err == nil {
		if followAdmitted != 0 || !link.Follow {
			return admissionDuplicate, nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE url_admissions SET follow_admitted = 1 WHERE url = ?", link.URL); err != nil {
			return admissionDuplicate, fmt.Errorf("promote admitted asset to page: %w", err)
		}
		if err := insertWorkItem(ctx, tx, link); err != nil {
			return admissionDuplicate, err
		}
		return admissionPromoted, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return admissionDuplicate, fmt.Errorf("check URL admission: %w", err)
	}
	var admitted int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM url_admissions").Scan(&admitted); err != nil {
		return admissionDuplicate, fmt.Errorf("count admitted URLs: %w", err)
	}
	if admitted >= maxLinks {
		return admissionLimitReached, nil
	}
	follow := 0
	if link.Follow {
		follow = 1
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO url_admissions (url, follow_admitted, created_at) VALUES (?, ?, ?)", link.URL, follow, time.Now().UnixNano()); err != nil {
		return admissionDuplicate, fmt.Errorf("save URL admission: %w", err)
	}
	if err := insertWorkItem(ctx, tx, link); err != nil {
		return admissionDuplicate, err
	}
	if err := incrementCrawlStat(ctx, tx, crawlStatDelta{Group: link.Group, Metric: "links", Value: 1}); err != nil {
		return admissionDuplicate, err
	}
	return admissionAccepted, nil
}

func incrementCrawlStat(ctx context.Context, tx *sql.Tx, stat crawlStatDelta) error {
	if stat.Value == 0 {
		return nil
	}
	if stat.Value < 0 {
		return fmt.Errorf("crawl statistic %q cannot be decremented", stat.Metric)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO crawl_stats (group_name, metric, key, value)
		VALUES (?, ?, ?, ?) ON CONFLICT(group_name, metric, key) DO UPDATE SET value = value + excluded.value`,
		stat.Group, stat.Metric, stat.Key, stat.Value); err != nil {
		return fmt.Errorf("update crawl statistic: %w", err)
	}
	return nil
}

func (s *crawlStore) retryWork(ctx context.Context, id int64) error {
	result, err := s.db.ExecContext(ctx, "UPDATE work_items SET status = ?, updated_at = ? WHERE id = ? AND status = ?", workPending, time.Now().UnixNano(), id, workInProgress)
	if err != nil {
		return fmt.Errorf("return interrupted crawl work to pending: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check retryable crawl work: %w", err)
	}
	if updated != 1 {
		return fmt.Errorf("cannot retry crawl work %d: it is not in progress", id)
	}
	return nil
}

func insertWorkItem(ctx context.Context, tx *sql.Tx, link Link) error {
	follow := 0
	if link.Follow {
		follow = 1
	}
	now := time.Now().UnixNano()
	if _, err := tx.ExecContext(ctx, `INSERT INTO work_items
		(url, follow, source_page, link_name, selector, group_name, status, attempts, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
		link.URL, follow, link.SourcePage, link.LinkName, link.Selector, link.Group, workPending, now, now); err != nil {
		return fmt.Errorf("save crawl work item: %w", err)
	}
	return nil
}

func (s *crawlStore) claimWork(ctx context.Context) (*crawlWork, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin work claim: %w", err)
	}
	var work crawlWork
	var follow int
	var status string
	err = tx.QueryRowContext(ctx, `SELECT id, url, follow, source_page, link_name, selector, group_name, attempts, status
		FROM work_items WHERE status = ? ORDER BY id LIMIT 1`, workPending).Scan(
		&work.ID, &work.Link.URL, &follow, &work.Link.SourcePage, &work.Link.LinkName, &work.Link.Selector,
		&work.Link.Group, &work.Attempts, &status)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return nil, nil
	}
	if err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("select pending crawl work: %w", err)
	}
	result, err := tx.ExecContext(ctx, "UPDATE work_items SET status = ?, attempts = attempts + 1, updated_at = ? WHERE id = ? AND status = ?", workInProgress, time.Now().UnixNano(), work.ID, workPending)
	if err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("claim crawl work: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("check claimed crawl work: %w", err)
	}
	if updated != 1 {
		_ = tx.Rollback()
		return nil, errors.New("pending crawl work changed while claiming it")
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit crawl work claim: %w", err)
	}
	work.Link.Follow = follow != 0
	work.Attempts++
	return &work, nil
}

func (s *crawlStore) completeWork(ctx context.Context, id int64) error {
	result, err := s.db.ExecContext(ctx, "UPDATE work_items SET status = ?, updated_at = ? WHERE id = ? AND status = ?", workCompleted, time.Now().UnixNano(), id, workInProgress)
	if err != nil {
		return fmt.Errorf("complete crawl work: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check completed crawl work: %w", err)
	}
	if updated != 1 {
		return fmt.Errorf("cannot complete crawl work %d: it is not in progress", id)
	}
	return nil
}

func (s *crawlStore) counts(ctx context.Context) (workCounts, error) {
	var counts workCounts
	rows, err := s.db.QueryContext(ctx, "SELECT status, COUNT(*) FROM work_items GROUP BY status")
	if err != nil {
		return counts, fmt.Errorf("count crawl work: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var count int64
		if err := rows.Scan(&status, &count); err != nil {
			return counts, fmt.Errorf("count crawl work: %w", err)
		}
		switch status {
		case workPending:
			counts.Pending = count
		case workInProgress:
			counts.InProgress = count
		case workCompleted:
			counts.Completed = count
		}
	}
	if err := rows.Err(); err != nil {
		return counts, fmt.Errorf("count crawl work: %w", err)
	}
	return counts, nil
}

func (s *crawlStore) setCrawlComplete(ctx context.Context) error {
	counts, err := s.counts(ctx)
	if err != nil {
		return err
	}
	if counts.Pending != 0 || counts.InProgress != 0 {
		return fmt.Errorf("cannot mark crawl complete with %d pending and %d in-progress work items", counts.Pending, counts.InProgress)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE crawl_meta SET value = '1' WHERE key = 'completed'"); err != nil {
		return fmt.Errorf("mark crawl complete: %w", err)
	}
	return nil
}

func (s *crawlStore) crawlComplete(ctx context.Context) (bool, error) {
	var value string
	if err := s.db.QueryRowContext(ctx, "SELECT value FROM crawl_meta WHERE key = 'completed'").Scan(&value); err != nil {
		return false, fmt.Errorf("read crawl completion status: %w", err)
	}
	return value == "1", nil
}
