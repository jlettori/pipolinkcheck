# PipoLinkCheck — Specification

A concurrent website crawler that discovers and reports broken links. It follows `<a>`, `<img>`, `<link>`, `<script>`, `<video>`, and `<source>` HTML tags, resolves relative URLs against a base URL, enforces scope restrictions, and writes every broken link to a semicolon-delimited CSV report.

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
| `-maxlinks` | int | `100000` | Maximum unique links to crawl |
| `-output` | string | *(derived from URL)* | Output CSV file path |
| `-user-agent` | string | `Mozilla/5.0 (compatible; PipoLinkCheckBot/1.0)` | User-Agent header |
| `-verbose` | bool | `true` | Enable detailed logging |
| `-insecure-tls` | bool | `false` | Skip TLS certificate verification |
| `-no-external` | bool | `false` | Skip links outside allowed URL prefixes |

---

## Types

### `LinkType`

Categorises the HTML element from which a URL was extracted.

```go
type LinkType int

const (
    LinkTypeHyperlink LinkType = iota // "hyperlink"
    LinkTypeImage                     // "image"
    LinkTypeCSS                       // "css"
    LinkTypeScript                    // "script"
    LinkTypeVideo                     // "video"
)
```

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
| 1001 | Request construction failed |
| 1002 | HTTP request failed (connection-level) |
| 1003 | Link processing panicked |

### `Config`

All runtime configuration, populated from CLI flags or via `NewConfigWithOptions`.

```go
type Config struct {
    BaseURL      string   // starting URL of the crawl
    AllowedURLs  string   // comma-separated allowed URL prefixes
    ExcludedURLs string   // comma-separated excluded URL prefixes
    UserAgent    string   // sent with every HTTP request
    MaxReqs      int      // maximum requests per second
    Workers      int      // number of parallel workers (0 = auto)
    MaxLinks     int      // max unique links to crawl
    OutputFile   string   // path of the output CSV file
    LogFile      string   // path of the stats log file
    Verbose      bool     // enables detailed logging
    InsecureTLS  bool     // skips TLS verification
    NoExternal   bool     // skips checking links outside allowed prefixes
}
```

### `Link`

A discovered URL awaiting fetch.

```go
type Link struct {
    SourcePage string   // page where this link was found
    URL        string   // resolved absolute URL
    Type       LinkType // category of the resource
    LinkName   string   // visible link text (hyperlinks only)
    Selector   string   // CSS-like path identifying the element
}
```

### `BrokenLink`

A link that failed validation, written to the CSV report.

```go
type BrokenLink struct {
    LinkType   LinkType   // category of resource
    StatusCode ErrorCode  // HTTP status or internal error code
    SourcePage string     // page the broken link was found on
    LinkName   string     // visible link text
    Selector   string     // CSS-like element path
    BrokenURL  string     // URL that was broken
    ErrorMsg   string     // error description
}
```

---

## Public API

### Configuration

| Function | Signature | Description |
|----------|-----------|-------------|
| `NewConfig` | `func NewConfig() (*Config, error)` | Parses CLI flags into a `Config`. |
| `NewConfigWithOptions` | `func NewConfigWithOptions(cfg *Config) (*Config, error)` | Creates a `Config` from provided values (for embedding). |

### Crawler

| Function | Signature | Description |
|----------|-----------|-------------|
| `NewCrawler` | `func NewCrawler(cfg *Config, resultW *resultWriter) *Crawler` | Initialises a `Crawler` with the given config and result writer. |
| `(*Crawler).Run` | `func (c *Crawler) Run()` | Starts workers, seeds the base URL, blocks until the crawl completes. |
| `(*Crawler).Close` | `func (c *Crawler) Close()` | Releases crawler resources (stops rate limiter, waits for flush). |

### HTML Page

| Function | Signature | Description |
|----------|-----------|-------------|
| `NewHTMLPage` | `func NewHTMLPage(c *Crawler, body io.Reader, sourceURL string) *HTMLPage` | Wraps a page body and its source URL for link extraction. |
| `(*HTMLPage).ExtractLinks` | `func (p *HTMLPage) ExtractLinks()` | Tokenises HTML and enqueues all discovered URLs. |

### Statistics

| Function | Signature | Description |
|----------|-----------|-------------|
| `NewStats` | `func NewStats() *Stats` | Creates a zero-value `Stats`. |
| `(*Stats).RecordMime` | `func (st *Stats) RecordMime(mime string)` | Increments counter for a MIME type. |
| `(*Stats).RecordLink` | `func (st *Stats) RecordLink(linkType LinkType)` | Increments count of enqueued links of a type. |
| `(*Stats).RecordError` | `func (st *Stats) RecordError(linkType LinkType, statusCode ErrorCode)` | Records a broken link by type and status. |
| `(*Stats).Print` | `func (st *Stats) Print(w io.Writer)` | Writes the crawl summary to `w`. |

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
| `(*resultWriter).writeBrokenLink` | `func (rw *resultWriter) writeBrokenLink(bl BrokenLink)` | Formats and buffers a CSV row. |
| `(*resultWriter).Err` | `func (rw *resultWriter) Err() error` | Returns the first write/flush/close error. |
| `(*resultWriter).Close` | `func (rw *resultWriter) Close() error` | Flushes remaining rows, closes the file. |

---

## Internal Constants

| Name | Value | Notes |
|------|-------|-------|
| `requestTimeout` | `15s` | Per-request HTTP timeout |
| `maxRetries` | `3` | Retry attempts for transient errors |
| `backoffBase` | `200ms` | Initial retry delay |
| `backoffMax` | `2s` | Maximum retry delay |
| `maxRedirects` | `10` | Maximum HTTP redirects per request |
| `maxBodySize` | `10 MB` | Maximum HTML body bytes parsed for links |
| `linkQueueSize` | `10000` | Buffered channel capacity for discovered links |
| `resultsQueueSize` | `100` | Buffered channel capacity for broken links |
| `flushInterval` | `500ms` | CSV buffer flush interval |
| `csvSeparator` | `;` | CSV field delimiter |
| `maxSelectorClasses` | `3` | Maximum CSS classes in selector path |

---

## Crawl Flow

```
main()
 ├─ NewConfig()            parse CLI flags
 ├─ newResultWriter()      open CSV output file
 ├─ NewCrawler()           build crawler
 ├─ Crawler.Run()
 │   ├─ spawn consumer     reads from resultCh, writes BrokenLinks
 │   ├─ spawn N workers    read from linkCh
 │   │   └─ processAndDone()
 │   │       ├─ Wait() on RateLimiter
 │   │       └─ process()
 │   │           ├─ fetch URL via HTTP client
 │   │           ├─ record MIME type in Stats
 │   │           ├─ if hyperlink + text/html:
 │   │           │   ├─ NewHTMLPage()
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
- Root-relative prefixes (e.g. `/docs`) are resolved against `-base`.
- A link's URL is checked against allowed prefixes using **exact host matching** (case-insensitive) and **path-element-boundary matching** to prevent look-alike host bypasses (e.g. `example.com.evil.com` is rejected).
- `-no-external` causes any URL whose host does not match an allowed prefix to be silently skipped.

### Redirect Validation

The HTTP client validates each redirect against the same allowed/excluded prefix rules. Redirects to out-of-scope URLs are terminated.

---

## HTTP Client

- **Timeout:** 15 seconds per request.
- **TLS:** Configurable verification; `-insecure-tls` disables certificate checks.
- **Proxies:** Respects `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` environment variables.
- **Redirects:** Up to 10 hops; validated against scope on each hop.

### Retry Logic

On transient failures (timeouts, connection resets, temporary network errors):

1. Up to 3 attempts.
2. Full-jitter exponential backoff: `delay = random(0, min(backoffBase * 2^attempt, backoffMax))`.
3. Permanent errors (DNS failure, TLS handshake failure) are not retried.

---

## Rate Limiting

- Global token-bucket-style limiter shared across all workers.
- `Wait()` blocks until the next request slot is available based on a `nextAllowed` timestamp.
- **Adaptive:**
  - `Decrease()` is called on HTTP 429 (Too Many Requests).
  - A background goroutine auto-recovers the rate by +1 req/s every second up to the configured ceiling.
- **Range:** clamped to [2, 20] req/s.

---

## Output

### CSV Report

- **Path:** derived from the base URL hostname, or overridden via `-output`.
- **Encoding:** UTF-8 with BOM.
- **Delimiter:** semicolon (`;`).
- **Flush:** every 500ms.

| Column | Content |
|--------|---------|
| Link Type | `hyperlink`, `image`, `css`, `script`, or `video` |
| Source Page | URL of the page where the broken link was found |
| Link Name | Visible text of the link (hyperlinks only) |
| Selector | CSS-like path identifying the element in the page |
| Broken Link | The URL that failed |
| Status Code | HTTP status code or internal error code (1001–1003) |
| Error message | Human-readable error description |

### Stats Log

- **Path:** `<output>.log`
- Contains:
  - Visited resources grouped by MIME type.
  - Enqueued links grouped by `LinkType`.
  - Broken links grouped by `LinkType` and `ErrorCode`.

---

## Security

| Mechanism | Location | Description |
|-----------|----------|-------------|
| CSV formula injection prevention | `result.go` | Cells starting with `=`, `+`, `-`, `@` are prefixed with a single quote. |
| Log sanitisation | `crawler.go` | Control characters (CR, LF, bytes < 0x20) are replaced with `_`. |
| Scope protection | `http.go` | Exact host matching prevents look-alike domain bypasses. |
| Scheme filtering | `crawler.go` | Only `http` and `https` URLs are followed; `mailto:`, `javascript:`, `tel:`, etc. are discarded. |
