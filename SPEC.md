# PipoLinkCheck — Specification

A concurrent website crawler that discovers and reports broken links. It follows `<a>`, `<img>`, `<link>`, `<script>`, `<video>`, and `<source>` HTML tags, resolves relative URLs, enforces scope restrictions, and writes broken-link results to a semicolon-delimited CSV report (or also visited results with `-log-all`). URLs are deduplicated, so normally only the first occurrence's source is reported; an asset may be processed again when promoted to a page.

**Language:** Go 1.26+  
**Module:** `github.com/jlettori/pipolinkcheck`  
**License:** Apache License 2.0

---

## CLI Flags

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `-base` | string | `https://example.com/` | Base URL to start crawling from |
| `-allowed` | string | *(same as `-base`)* | Comma-separated allowed URL prefixes |
| `-excluded` | string | *(empty)* | Comma-separated excluded URL prefixes |
| `-maxreqs` | int | `20` | Maximum requests per second (clamped to [2, 20]) |
| `-workers` | int | `0` (auto) | Worker goroutines (auto: `NumCPU - 1`, clamped to [2, 16]) |
| `-maxlinks` | int | `1000000` | Maximum unique links to crawl |
| `-output` | string | *(derived from URL)* | Output CSV file path |
| `-group-selector` | string | *(empty)* | CSS selector whose text supplies the group value of each page; discovered links inherit it |
| `-group-regex` | string | *(empty)* | Case-insensitive regex extracting the group value (first capture group, or whole match); must be used with `-group-selector` |
| `-soft-404-url` | string | *(empty)* | Redirect destination identifying broken internal links; absolute URL or URL reference resolved against `-base` |
| `-user-agent` | string | `Mozilla/5.0 (compatible; PipoLinkCheckBot/1.0)` | User-Agent header |
| `-verbose` | bool | `true` | Enable detailed logging |
| `-log-all` | bool | `false` | Log every visited link in the CSV result, not only broken ones; does not modify the summary CSV |
| `-log-excluded` | bool | `false` | Log qualifying explicit exclusions with code `1001`; exclusions are not errors |
| `-insecure-tls` | bool | `false` | Skip TLS certificate verification (Chrome `ignore-certificate-errors`) |
| `-no-external` | bool | `false` | Skip links outside allowed URL prefixes |
| `-render-tabs` | int | `4` | Number of Chrome tabs rendering pages concurrently (`0` uses the default 4) |
| `-chrome-profile` | string | *(auto-detected)* | Chrome user data directory for persistent cookies/login |
| `-headed` | bool | `false` | Show the Chrome window (for manual SAML/login) |
| `-login` | bool | `false` | Open Chrome at the base URL for manual login, then exit |
| `-config` | string | *(empty)* | TOML configuration file supplying default values for the options (command-line flags take precedence) |

### Configuration File

`-config` names a TOML file whose keys mirror the flag names (without the
leading dash), e.g. `base`, `maxreqs`, `log-all`, `user-agent`. Rules:

- Values in the file become the defaults of the corresponding flags; any
  option not present in the file keeps its built-in default.
- Command-line flags always override file values.
- Unknown keys and wrong value types are rejected with a parse error.
- `allowed` and `excluded` accept either a single comma-separated string or an
  array of prefixes.
- Parsing uses `github.com/pelletier/go-toml/v2` with unknown-field detection.

---

## Types

### `ErrorCode`

Represents an HTTP status code or an internal error code.

```go
type ErrorCode int
```

| Range | Meaning |
|-------|---------|
| 400–431, 451 | Standard HTTP client errors |
| 500–505, 511 | Standard HTTP server errors |
| 520–527, 530 | Cloudflare-specific errors |
| 999 | LinkedIn-specific error |
| 1001 | Explicitly excluded URL |
| 1002 | Request failed in Chrome (navigation/connection-level) |
| 1003 | Link processing panicked |

### `Config`

All runtime configuration, populated from a `-config` TOML file and CLI flags or via `NewConfigWithOptions`.

```go
type Config struct {
    BaseURL       string // starting URL of the crawl
    AllowedURLs   string // comma-separated allowed URL prefixes
    ExcludedURLs  string // comma-separated excluded URL prefixes
    UserAgent     string // sent with every HTTP request
    MaxReqs       int    // maximum requests per second
    Workers       int    // number of parallel workers (0 = auto)
    MaxLinks      int    // max unique links to crawl
    OutputFile    string // path of the output CSV file
    SummaryFile   string // path of the summary CSV file
    GroupSelector string // CSS selector whose text supplies a page's group value
    GroupRegex    string // case-insensitive regex extracting the group value
    Soft404URL    string // redirect destination that identifies a soft 404
    Verbose       bool   // enables detailed logging
    LogAll        bool   // logs every visited link in the CSV result, not only broken ones
    LogExcluded   bool   // logs explicitly excluded URLs
    InsecureTLS   bool   // skips TLS verification
    NoExternal    bool   // skips checking links outside allowed prefixes
    RenderTabs    int    // number of Chrome tabs rendering pages concurrently
    ChromeProfile string // Chrome user data directory (persistent login)
    Headed        bool   // show the Chrome window (for manual login)
    Login         bool   // open Chrome for manual login, then exit
}
```

`NewConfigWithOptions` validates and normalises `cfg` in place, adds defaults,
and populates the private parsed prefix lists `allowedURL` and `excludedURL`.
It also compiles the case-insensitive `groupMatcher` and requires
`GroupSelector` and `GroupRegex` to be supplied together. A nonempty
`Soft404URL` is resolved against the base URL and must resolve to an HTTP(S)
URL with a host and no fragment; the resolved URL is stored privately.

### `Link`

A discovered URL awaiting fetch.

```go
type Link struct {
    SourcePage string // page where this link was found
    URL        string // resolved absolute URL
    Follow     bool   // true for an <a href> page to fetch as HTML; false for an asset
    LinkName   string // visible text, or alt/title attribute
    Selector   string // CSS-like path identifying the element
    Group      string // group value inherited from the source page
}
```

### `BrokenLink`

A link written to the CSV report. `broken` is true when validation failed;
links emitted under `-log-all` have `broken=false` and no error message.
Excluded links also have `broken=false`, but carry an exclusion message.

```go
type BrokenLink struct {
    mimeType   string    // response MIME type, or "unknown" when unavailable or excluded
    statusCode ErrorCode // HTTP status or internal error code
    sourcePage string    // page the link was found on
    linkName   string    // visible text, or alt/title attribute
    selector   string    // CSS-like element path
    brokenURL  string    // URL that was checked
    errorMsg   string    // failure or exclusion description
    group      string    // group inherited from the source page
    broken     bool      // true when the link failed validation
}
```

---

## Public API

### Configuration

| Function | Signature | Description |
|----------|-----------|-------------|
| `NewConfig` | `func NewConfig() (*Config, error)` | Loads the optional `-config` TOML file, parses CLI flags into a `Config`, and validates it. |
| `NewConfigWithOptions` | `func NewConfigWithOptions(cfg *Config) (*Config, error)` | Creates a `Config` from provided values (for embedding). |

### Crawler

| Function | Signature | Description |
|----------|-----------|-------------|
| `NewCrawler` | `func NewCrawler(ctx context.Context, cfg *Config, resultW *resultWriter) *Crawler` | Initialises a `Crawler` with the given context, config, and result writer, starting a dedicated Chrome renderer. |
| `NewCrawlerWithBrowser` | `func NewCrawlerWithBrowser(ctx context.Context, cfg *Config, resultW *resultWriter, browser *browserRenderer) *Crawler` | Initialises a `Crawler` that reuses a caller-owned Chrome renderer; `Close` does not close that renderer. |
| `(*Crawler).Run` | `func (c *Crawler) Run() error` | Runs the crawl; returns cancellation, browser startup, or output errors. |
| `(*Crawler).Close` | `func (c *Crawler) Close() error` | Releases crawler resources and returns any result-writer error. |

### HTML Page

| Function | Signature | Description |
|----------|-----------|-------------|
| `NewHTMLPage` | `func NewHTMLPage(c *Crawler, body io.Reader, sourceURL string) *HTMLPage` | Wraps a page body and its source URL with an empty group value. |
| `NewHTMLPageWithGroup` | `func NewHTMLPageWithGroup(c *Crawler, body io.Reader, sourceURL, group string) *HTMLPage` | Wraps a page whose discovered links inherit `group`. |
| `(*HTMLPage).ExtractLinks` | `func (p *HTMLPage) ExtractLinks()` | Tokenises HTML and enqueues all discovered URLs. |

### Browser Renderer (internal)

| Function | Signature | Description |
|----------|-----------|-------------|
| `newBrowserRenderer` | `func newBrowserRenderer(parent context.Context, profile string, headed bool, tabs int, insecureTLS bool, userAgent string, extraOpts ...chromedp.ExecAllocatorOption) (*browserRenderer, error)` | Starts Chrome with an optional persistent profile and a pool of tabs for concurrent navigations; `extraOpts` are appended to the allocator options (the test harness passes `chromedp.NoSandbox` on Linux CI). |
| `(*browserRenderer).Fetch` | `func (r *browserRenderer) Fetch(targetURL string, wantHTML bool) (fetchResult, error)` | Navigates Chrome and returns the status, content type, and rendered HTML without group extraction. |
| `(*browserRenderer).FetchWithGroup` | `func (r *browserRenderer) FetchWithGroup(targetURL string, wantHTML bool, groupSelector string, groupMatcher *regexp.Regexp) (fetchResult, error)` | Like `Fetch`, and additionally extracts a group value from the first element matching the CSS selector using the case-insensitive regex. |
| `groupFromText` | `func groupFromText(text string, matcher *regexp.Regexp) string` | Extracts the first capture group (or the whole match) from selector text. |
| `(*browserRenderer).WaitForLogin` | `func (r *browserRenderer) WaitForLogin(ctx context.Context, targetURL string, inScope func(string) bool) error` | Opens `targetURL` and blocks until the page is back in scope and settled, detecting the end of a SAML/SSO login. |
| `(*browserRenderer).Close` | `func (r *browserRenderer) Close()` | Saves the login, then releases the browser process gracefully. |
| `(*browserRenderer).saveSessionCookies` | `func (r *browserRenderer) saveSessionCookies(ctx context.Context)` | Re-sets session cookies with an expiry so the login survives the next run. |
| `(*browserRenderer).maybeSaveSessionCookies` | `func (r *browserRenderer) maybeSaveSessionCookies(ctx context.Context)` | Saves session cookies at most once per `cookieSaveInterval`. |
| `persistentCookieParams` | `func persistentCookieParams(cookies []*network.Cookie, expires time.Time) []*network.CookieParam` | Converts session cookies into cookie parameters that expire at `expires`. |

### Statistics

| Function | Signature | Description |
|----------|-----------|-------------|
| `NewStats` | `func NewStats() *Stats` | Creates a zero-value `Stats`. |
| `(*Stats).RecordMime` | `func (st *Stats) RecordMime(mime string)` | Increments counter for a MIME type. |
| `(*Stats).RecordLink` | `func (st *Stats) RecordLink()` | Increments the count of enqueued links. |
| `(*Stats).RecordError` | `func (st *Stats) RecordError(mime string, statusCode ErrorCode)` | Records a broken link by MIME type and status. |
| `(*Stats).For` | `func (st *Stats) For(group string) *Stats` | Returns the counter bucket for `group`; the empty group is the root. |
| `(*Stats).Print` | `func (st *Stats) Print(w io.Writer)` | Writes a human-readable crawl summary to `w`. |
| `(*Stats).PrintCSV` | `func (st *Stats) PrintCSV(w io.Writer) error` | Writes the summary as `Group;Section;Key;Count` rows and returns any write error. |

### Rate Limiter

| Function | Signature | Description |
|----------|-----------|-------------|
| `NewRateLimiter` | `func NewRateLimiter(requestsPerSecond int) *RateLimiter` | Creates a rate limiter capped at `requestsPerSecond`. |
| `(*RateLimiter).Wait` | `func (rl *RateLimiter) Wait()` | Blocks until the next request is allowed. |
| `(*RateLimiter).Increase` | `func (rl *RateLimiter) Increase()` | Adds 1 req/s (up to the configured ceiling). |
| `(*RateLimiter).Decrease` | `func (rl *RateLimiter) Decrease()` | Subtracts 1 req/s (minimum 2). |
| `(*RateLimiter).Stop` | `func (rl *RateLimiter) Stop()` | Stops the auto-increase background goroutine. |

### Result Writer

| Function | Signature | Description |
|----------|-----------|-------------|
| `newResultWriter` | `func newResultWriter(filename string) (*resultWriter, error)` | Creates the CSV file, writes the BOM and header (including the always-present `Group` column), and starts the periodic flush goroutine. |
| `(*resultWriter).writeBrokenLink` | `func (rw *resultWriter) writeBrokenLink(bl BrokenLink)` | Formats and buffers a CSV row. |
| `(*resultWriter).Err` | `func (rw *resultWriter) Err() error` | Returns the first write/flush/close error. |
| `(*resultWriter).Close` | `func (rw *resultWriter) Close() error` | Flushes remaining rows, closes the file. |

---

## Internal Constants

| Name | Value | Notes |
|------|-------|-------|
| `minWorkers` | `2` | Minimum crawl worker goroutines |
| `maxWorkers` | `16` | Maximum crawl worker goroutines |
| `inFlightPerWorker` | `4` | Concurrent link-processing slots per worker |
| `defaultRenderTabs` | `4` | Default number of concurrent Chrome rendering tabs |
| `maxRenderTabs` | `16` | Maximum number of concurrent Chrome rendering tabs |
| `loginPollInterval` | `500ms` | How often the login wait checks the active page |
| `loginSettleDelay` | `1s` | How long an in-scope page must stay loaded before the crawl starts |
| `renderSettleDelay` | `1500ms` | How long rendering waits for JavaScript before the HTML is read |
| `sessionCookieTTL` | `30 days` | Expiry given to session cookies so a manual login survives the next run |
| `cookieSaveInterval` | `15s` | Minimum interval between cookie saves during a crawl |
| `shutdownTimeout` | `10s` | Upper bound for a graceful Chrome shutdown |
| `minReqsPerSecond` | `2` | Minimum requests-per-second rate |
| `maxReqsPerSecond` | `20` | Maximum requests-per-second rate |
| `defaultMaxLinks` | `1000000` | Default bound on unique crawled links |
| `linkQueueSize` | `50000` | Buffered channel capacity for discovered links |
| `resultsQueueSize` | `1000` | Buffered channel capacity for broken links |
| `flushInterval` | `500ms` | CSV buffer flush interval |
| `csvSeparator` | `;` | CSV field delimiter |
| `maxSelectorClasses` | `3` | Maximum CSS classes per element in selector path |

---

## Crawl Flow

The flow below describes the current implementation. The planned SQLite
recovery and export flow is specified separately under Output.

```
main()
 ├─ NewConfig()            load -config TOML file, parse CLI flags
 ├─ newResultWriter()      open CSV output file
 ├─ NewCrawler(ctx, ...)   build crawler and Chrome renderer
 ├─ if -headed: open base URL, wait for login to land back in scope
 ├─ Crawler.Run() error
 │   ├─ spawn consumer     reads from resultCh, writes BrokenLinks
 │   ├─ spawn N workers    read from linkCh
 │   │   └─ processAndDone()
 │   │       ├─ Wait() on RateLimiter
 │   │       └─ processRendered() via Chrome
 │   │           ├─ record MIME type in Stats[group]
 │   │           ├─ if follow + text/html:
 │   │           │   ├─ NewHTMLPageWithGroup()
 │   │           │   └─ ExtractLinks()
 │   │           │       ├─ tokenise HTML
 │   │           │       ├─ for each <a|img|link|script|video|source>:
 │   │           │       │   ├─ resolve relative URL
 │   │           │       │   ├─ build CSS selector
 │   │           │       │   └─ enqueueLink()
 │   │           │       │       ├─ deduplicate via sync.Map
 │   │           │       │       ├─ check MaxLinks cap
 │   │           │       │       └─ send to linkCh
 │   │           └─ on error: reportError() → send to resultCh
 │   └─ wg.Wait()          block until all links processed
 └─ Crawler.Close()        stop rate limiter, flush CSV
```

---

## Scope Enforcement

### Allowed / Excluded Prefixes

- `-allowed` and `-excluded` accept comma-separated URL prefixes.
- When `-allowed` is omitted it defaults to `-base`; when supplied it replaces that default, so the root host must be listed explicitly to keep crawling it.
- Root-relative prefixes (e.g. `/docs`) are resolved against `-base`.
- Prefix matching checks scheme, exact host (case-insensitive), and path-element boundaries; excluded prefixes take precedence.
- `-no-external` skips checking URLs outside this scope. Explicit exclusions are logged with `-log-excluded`; other out-of-scope URLs are not.
- Without `-no-external`, excluded links may be checked but excluded pages are not followed. After a successful non-3xx fetch, an excluded original URL is logged only for page links; an exclusion reported after fetching is marked `already fetched`. Fetch errors and 429/3xx statuses are handled earlier.

### Redirect Validation

Chrome follows redirects before the final URL is checked against the same scope rules. HTTP error and other status handling occurs first. For an otherwise successful out-of-scope destination, no MIME is recorded and no links are parsed; an explicitly excluded destination is logged with `-log-excluded` and marked `already fetched`.

When `-soft-404-url` (or TOML `soft-404-url`) is set, a successfully fetched
allowed, non-excluded original URL is reported as broken if its final URL
differs from the original and matches the configured destination. This check
occurs before destination scope enforcement; it applies to pages and assets,
and the error page is not traversed. HTTP 429, other HTTP errors and final
3xx statuses are handled before this check. Direct visits, external original
URLs and redirects elsewhere are not classified as soft 404s.

URL comparison ignores fragments, compares scheme and host case-insensitively,
treats an empty path as `/`, and compares escaped paths, raw query strings and
the presence of an empty query exactly. The report retains the final HTTP
status and uses `redirected to soft-404 page: <final URL>` as its error message;
the broken link is counted in the summary even if that status is 200.

Relative links on an allowed redirected page resolve against its final URL, or against the first HTML `<base href>` when present. A URL first discovered as an asset can also be scheduled once for page traversal if later discovered as a link.

---

## Browser (Chrome)

Resources are fetched through Chrome. `processRendered` is the only crawling process; there is no plain-HTTP fallback. 
Chrome can render `application/xhtml+xml`, but link extraction is limited to `text/html`; 
an XHTML starting URL is reported as a non-HTML initial page.

- **Engine:** Chrome/Chromium via chromedp, in a pool of tabs (`-render-tabs`).
- **TLS:** verification on by default; `-insecure-tls` maps to Chrome's `ignore-certificate-errors`.
- **User-Agent:** `-user-agent` overrides Chrome's User-Agent header.
- **Profile:** `-chrome-profile` persistent user data dir; `-headed` shows the window; `-login` for interactive SAML/SSO login.
- **Interactive authentication:** headed crawls use one tab regardless of `-render-tabs`, preserving same-origin `sessionStorage` from manual login during that run. `-login` is a separate process, so tab-scoped `sessionStorage` cannot survive it; session cookies are persisted to the profile.
- **Browser loss:** when Chrome's connection closes during stored work, the current item is returned to pending and the crawl fails with an error; a later run can resume it.
- **Redirects:** followed by Chrome; the final URL is scope-checked.

---

## Rate Limiting

- Global token-bucket-style limiter shared across all workers.
- `Wait()` blocks until the next request slot is available based on a `nextAllowed` timestamp.
- **Adaptive:**
  - `Decrease()` is called on HTTP 429 (Too Many Requests).
  - A background goroutine auto-recovers the rate by +1 req/s every second up to the configured ceiling.
- **Range:** clamped to [2, 20] req/s.
- HTTP 429 and final 3xx responses are not reported as errors; they produce a result row only with `-log-all` and do not increment visited-resource MIME statistics.
- Slots are reserved after acquiring processing capacity but before acquiring browser tabs, so actual navigation starts can still bunch up. Redirects, subresources, and JavaScript requests are not individually rate-limited.
- Unique URL admission is serialized so concurrent discoveries cannot exceed the link limit. Promoting a previously discovered asset to a page does not consume another unique URL slot.

---

## Output

### SQLite Persistence and Recovery

- **Authoritative state:** a `modernc.org/sqlite` SQLite database stores crawl
  configuration, discovered and pending work, results and statistics. CSVs
  are derived exports and are not used to recover the crawl.
- **Location and identity:** the database is in the current working directory.
  Its filename uses a sanitized host (and port, if any) and path prefix followed
  by the first 16 hexadecimal characters of the full base URL's SHA-256 hash:
  `<prefix>-<hash>.sqlite`. The prefix excludes credentials and query values;
  distinct full URLs get distinct hash inputs.
- **Ownership:** one process holds the exclusive `<database>.lock` file lock
  while using the database. Another process attempting to use it must fail;
  the existence of the lock file alone does not indicate ownership.
- **Compatibility:** reopening requires matching effective crawl settings and
  allowed/excluded scope rules, including request rate, workers, link limit,
  browser/profile, grouping, and result-selection settings. Presentation
  options such as output paths and verbosity may change. Incompatible settings
  are rejected without mixing state.
- **Recovery:** unfinished pending work and work interrupted in progress are
  resumed at least once; a request may therefore be repeated. If the crawl is
  already complete, a rerun only exports the stored results and does not start
  Chrome or perform another crawl.
- **Exports:** neither CSV is touched while workers run. Once all workers have
  stopped, including on cancellation, each CSV is written and atomically
  replaced separately; replacement of the two files is not a single atomic
  operation. Export failures are reported, leave the database available, and
  are retried on rerun.
- **Reset and confidentiality:** with no process using the database, delete the
  database and its SQLite `-wal` and `-shm` sidecars to start a fresh crawl;
  the `.lock` file may also be removed only when no process is using it. The
  database and sidecars can contain sensitive URLs, query values, discovered
  content and results and must be protected accordingly.

### CSV Report

- **Path:** derived from the base URL host and path, or overridden via `-output`.
- **Encoding:** UTF-8 with BOM.
- **Delimiter:** semicolon (`;`).
- **Flush:** every 500ms.

| Column | Content |
|--------|---------|
| MIME Type | Lowercase response MIME type without parameters, or `unknown` when unavailable or for exclusion rows |
| Source Page | URL of the page where the broken link was found |
| Link Name | Anchor `title` when present, otherwise visible text; assets use `alt`/`title` attributes |
| Selector | CSS-like path identifying the element in the page |
| Link | The checked or explicitly excluded URL |
| Status Code | HTTP status code or internal code (1001–1003) |
| Error message | Human-readable failure or exclusion description |
| Group | Group inherited from the source page |

Grouping is enabled with `-group-selector` and `-group-regex`. The first matching
element's text is evaluated with a case-insensitive regex; the first capture
group (or the whole match when there is no capture group) becomes the group.
When extraction produces no group, the page retains its incoming link's group
(initially empty). Discovered links inherit that group, and `-log-all` rows
are grouped too. One CSV is produced — files are not split.

### Summary CSV

- **Path:** the output CSV path with its extension replaced by `.summary.csv` (e.g. `out.csv` → `out.summary.csv`); no `.log` file is written
- **Format:** semicolon-delimited, header `Group;Section;Key;Count`
- **Sections:** visited resources by MIME type, links enqueued, errors by MIME type, errors by status code, total errors
- The `Group` column is always present and empty when grouping is not configured.
- `-log-all` and exclusion logging do not add errors to this file.

---

## Security

| Mechanism | Location | Description |
|-----------|----------|-------------|
| CSV formula injection prevention | `result.go`, `stats.go` | Cells whose first non-space character is `=`, `+`, `-`, or `@` are prefixed with a single quote; this covers the `Group` column in both the report and the summary. |
| Log sanitisation | `crawler.go` | Selected logged values are sanitized by replacing control characters (CR, LF, bytes < 0x20) with `_`; not all log messages use this sanitization. |
| Scope protection | `http.go` | Exact host matching prevents look-alike domain bypasses. |
| Scheme filtering | `config.go`, `htmlpage.go` | The base URL must use `http`/`https`, and discovered links with any other scheme (`mailto:`, `javascript:`, `tel:`, etc.) are discarded. |

Scope filters are not a network security boundary: Chrome can contact redirect destinations and load subresources before scope validation. Use network isolation for untrusted sites.
