package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
)

// Crawler manages the state, concurrency, and rate limiting of the crawl.
type Crawler struct {
	ctx         context.Context  // cancelled to abort the crawl; stops discovery and in-flight requests.
	cfg         *Config          // holds the crawl configuration.
	httpClient  *http.Client     // performs HTTP requests with scope and TLS settings applied.
	browser     *browserRenderer // Chrome renderer used for JavaScript pages (optional).
	rateLimiter *RateLimiter     // throttles requests to the configured rate.
	resultW     *resultWriter    // writes broken-link records to the CSV output.
	stats       *Stats           // accumulates crawl counters.

	visited      sync.Map        // tracks URLs that have already been enqueued.
	visitedCount atomic.Int64    // number of unique links enqueued.
	capLogged    atomic.Bool     // records whether the link limit warning was logged.
	wg           sync.WaitGroup  // tracks in-flight link processing.
	consumerWg   sync.WaitGroup  // tracks the result consumer goroutine.
	procSem      chan struct{}   // counting semaphore bounding concurrent link processing.
	linkCh       chan Link       // delivers discovered links to workers.
	resultCh     chan BrokenLink // delivers broken links to the consumer.
}

// Link represents a discovered URL and its context within the crawled site.
type Link struct {
	SourcePage string // URL of the page where this link was found.
	URL        string // resolved absolute URL.
	Follow     bool   // true for an <a href> page to fetch as HTML; false for an asset.
	LinkName   string // visible text, or alt/title attribute, of the link.
	Selector   string // CSS-like path identifying the element's location on the page.
}

// NewCrawler creates a fully initialised Crawler from a Config, writing broken
// link results to the provided result writer. Cancelling ctx aborts the crawl:
// no further links are discovered and in-flight requests are cancelled.
// Crawler.Close closes resultW; the caller must not close it separately.
func NewCrawler(ctx context.Context, cfg *Config, resultW *resultWriter) *Crawler {
	if ctx == nil {
		ctx = context.Background()
	}

	c := &Crawler{
		ctx:         ctx,
		cfg:         cfg,
		httpClient:  newHTTPClient(cfg.allowedURL, cfg.excludedURL, cfg.InsecureTLS),
		rateLimiter: NewRateLimiter(cfg.MaxReqs),
		stats:       NewStats(),
		linkCh:      make(chan Link, linkQueueSize),
		resultCh:    make(chan BrokenLink, resultsQueueSize),
		procSem:     make(chan struct{}, cfg.Workers*inFlightPerWorker),
	}
	if cfg.Render {
		r, err := newBrowserRenderer(ctx, cfg.ChromeProfile, cfg.Headed, cfg.RenderTabs)
		if err != nil {
			log.Printf("failed to start Chrome renderer: %v", err)
		} else {
			c.browser = r
		}
	}
	c.resultW = resultW
	return c
}

// Close releases the crawler's underlying resources (rate limiter, HTTP connections, result writer).
func (c *Crawler) Close() {
	c.rateLimiter.Stop()
	c.httpClient.CloseIdleConnections()
	if c.browser != nil {
		c.browser.Close()
	}
	if err := c.resultW.Close(); err != nil {
		log.Printf("failed to close result writer: %v", err)
	}
}

// Run starts the worker goroutines, seeds the crawl, and blocks until all links
// are processed. After Run returns the link and result channels are closed.
// It returns the context error if the crawl was aborted by cancellation, in
// which case results collected so far have still been flushed to disk.
func (c *Crawler) Run() error {
	c.consumerWg.Go(func() {
		for res := range c.resultCh {
			c.resultW.writeBrokenLink(res)

			// Only actual failures are logged as broken; links emitted under
			// -log-all are still written to CSV but are not errors.
			if res.broken {
				log.Printf("broken %s - %s in page %s - Status %d - error - %s", res.mimeType, sanitizeLog(res.brokenURL), sanitizeLog(res.sourcePage), res.statusCode, sanitizeLog(res.errorMsg))
			}
		}
	})

	for range c.cfg.Workers {
		go c.worker()
	}

	log.Printf("Starting crawl on %s...", c.cfg.BaseURL)
	c.enqueueLink(Link{SourcePage: "", URL: c.cfg.BaseURL, Follow: true})
	c.wg.Wait()
	close(c.linkCh)
	close(c.resultCh)
	c.consumerWg.Wait()

	if err := c.resultW.Err(); err != nil {
		log.Printf("result writer error: %v", err)
	}

	logFile, err := os.Create(c.cfg.LogFile)
	if err != nil {
		log.Printf("Failed to create stats log file: %v", err)
		c.stats.Print(os.Stdout)

		return c.requestContext().Err()
	}

	c.stats.Print(io.MultiWriter(os.Stdout, logFile))
	logFile.Close()

	return c.requestContext().Err()
}

// sanitizeLog neutralises control characters in remote-controlled strings
// (URLs, server status text, error messages) before they reach a log line, so a
// hostile page cannot forge or corrupt log records with embedded newlines/CRs.
func sanitizeLog(s string) string {
	if s == "" {
		return s
	}
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r < 0x20 {
			return '_'
		}
		return r
	}, s)
}

// requestContext returns the crawler's context, substituting
// context.Background() when none was set so a partially constructed Crawler
// still performs requests. http.NewRequestWithContext rejects a nil context.
func (c *Crawler) requestContext() context.Context {
	if c.ctx == nil {
		return context.Background()
	}

	return c.ctx
}

// cancelled reports whether the crawl has been aborted. A Crawler built without
// a context (as tests do when constructing one directly) is never cancelled.
func (c *Crawler) cancelled() bool {
	if c.ctx == nil {
		return false
	}

	return c.ctx.Err() != nil
}

// worker is the main loop of a crawl goroutine: it consumes links and spawns a
// processing goroutine for each, so the worker immediately returns to draining
// linkCh. Processing enqueues newly discovered links on the same channel, so
// when the buffer is full the processing goroutines block on send while the
// worker pool keeps receiving; processing inline could instead leave every
// worker blocked on a send with a full buffer and no receiver left to drain it.
//
// After cancellation the worker keeps draining linkCh but discards each link,
// balancing its WaitGroup increment. It must not simply return on cancellation:
// a link still sitting in the buffer has an outstanding wg count that only
// processAndDone or this loop can balance, so exiting early would strand it and
// hang Run's wg.Wait.
func (c *Crawler) worker() {
	for link := range c.linkCh {
		if c.cancelled() {
			c.wg.Done()

			continue
		}
		c.rateLimiter.Wait()
		go c.processAndDone(link)
	}
}

// processAndDone runs safeProcess for a link and accounts for its completion.
// Each link is counted by enqueueLink with wg.Add(1), balanced by the Done here.
//
// The concurrency permit is taken here, inside the spawned goroutine, and not
// in the worker. A worker that blocked on the permit instead would stop
// draining linkCh, while the links already processing can themselves be
// blocked trying to send newly discovered links onto that same full queue,
// leaving nothing able to drain it. Parking the extra goroutines on the
// semaphore bounds the requests actually in flight (and the memory pinned by
// their bodies), which is the resource that matters.
func (c *Crawler) processAndDone(link Link) {
	defer c.wg.Done()

	// A nil channel blocks forever, so a Crawler built without a permit
	// channel would hang here; treat that as an unlimited crawler.
	if c.procSem != nil {
		c.procSem <- struct{}{}
		defer func() { <-c.procSem }()
	}

	c.safeProcess(link)
}

// safeProcess runs process, converting any panic into a recorded broken-link
// error so a single bad page neither crashes the crawl nor deadlocks wg.Wait.
func (c *Crawler) safeProcess(link Link) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic while processing %s: %v\n%s", sanitizeLog(link.URL), r, debug.Stack())
			c.reportError(link, "", errCodeProcessingPanic, fmt.Sprintf("panic: %v", r))
		}
	}()

	c.process(link)
}

// process fetches a single link, checks its status, and optionally parses its HTML for more links.
func (c *Crawler) process(link Link) {
	if c.cfg.Render && c.browser != nil {
		c.processRendered(link)
		return
	}

	// Drop work once cancelled rather than reporting every remaining link as a
	// failed request, which would flood the CSV with rows caused by the abort.
	if c.cancelled() {
		return
	}

	if c.cfg.Verbose {
		log.Printf("Crawling: %s", sanitizeLog(link.URL))
	}
	method := http.MethodGet
	if !link.Follow {
		method = http.MethodHead
	}

	// With -no-external, out-of-scope links are never requested, so pages on a
	// sensitive network cannot be made to probe hosts outside the allowed
	// prefixes merely by referencing them in crawled HTML.
	if c.cfg.NoExternal && !c.isAllowed(link.URL) {
		return
	}

	resp := c.do(link, method)
	if resp == nil {
		return
	}

	// Servers that don't implement HEAD commonly answer 405/501 even though the
	// resource itself is fine, so verify asset links with GET before declaring them broken.
	if !link.Follow && (resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented) {
		drainAndClose(resp)
		resp = c.do(link, http.MethodGet)
		if resp == nil {
			return
		}
	}

	// Reading the remainder of the body (capped) and closing lets the transport
	// return the connection to the idle pool for reuse, so early returns on error
	// and redirect responses no longer force a fresh TCP/TLS handshake per link.
	defer drainAndClose(resp)

	mimeType := c.mimeType(resp.Header.Get("Content-Type"))

	if resp.StatusCode == http.StatusTooManyRequests {
		// Throttled by the origin: back the rate off and stop here. The body of
		// a 429 is a rate-limit or bot-challenge page rather than site content,
		// so it must never be counted as a visited resource nor tokenised for
		// links below, which would enqueue the challenge page's own links.
		c.reportVisited(link, mimeType, resp.StatusCode)
		c.rateLimiter.Decrease()

		return
	}
	if resp.StatusCode >= 400 {
		c.reportError(link, mimeType, ErrorCode(resp.StatusCode), statusMessage(ErrorCode(resp.StatusCode)))

		return
	}

	// A 3xx reaching here is one we deliberately did not follow: the target
	// landed outside the allowed prefixes, hit an excluded prefix, or the chain
	// exceeded maxRedirects (see CheckRedirect). That is a scope decision rather
	// than a fault in the link, so it is skipped silently instead of being
	// reported as a broken link or parsed as page content.
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		c.reportVisited(link, mimeType, resp.StatusCode)

		return
	}

	c.stats.RecordMime(mimeType)
	c.reportVisited(link, mimeType, resp.StatusCode)

	if !link.Follow {
		return
	}

	if !c.isAllowed(link.URL) {
		return
	}

	if mimeType == "text/html" {
		body := io.LimitReader(resp.Body, maxBodySize)
		page := NewHTMLPage(c, body, link.URL)
		page.ExtractLinks()
	} else if link.SourcePage == "" {
		c.reportError(link, mimeType, ErrorCode(resp.StatusCode), "initial URL is not an HTML page")
	}
}

// drainAndClose discards up to maxDrainSize unread body bytes and closes the
// body. Net/http can only return a connection to the idle pool for reuse once
// its body has been read to EOF, so draining before closing avoids a new
// TCP/TLS handshake for every subsequent link. The cap keeps a large unread
// body from being downloaded in full just to reuse the connection. A nil resp
// or body is a no-op.
func drainAndClose(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainSize))
	resp.Body.Close()
}

// statusMessage returns a human-readable description for an error code. Defined
// codes use their ErrorCode label; any other real HTTP status falls back to the
// standard reason phrase so an undefined code never surfaces as "ErrorCode(N)".
func statusMessage(code ErrorCode) string {
	if label := code.String(); !strings.HasPrefix(label, "ErrorCode(") {
		return label
	}
	if text := http.StatusText(int(code)); text != "" {
		return text
	}
	return fmt.Sprintf("HTTP status %d", code)
}

// mimeType returns the lower-cased MIME type of a Content-Type header,
// dropping any parameters (e.g. "text/html; charset=utf-8" -> "text/html").
func (c *Crawler) mimeType(contentType string) string {
	before, _, _ := strings.Cut(contentType, ";")

	return strings.ToLower(strings.TrimSpace(before))
}

// enqueueLink sends a link to the channel unless it has already been visited.
// It is a no-op once the context is cancelled, so an aborted crawl stops
// discovering new links instead of filling the queue with work nobody will do.
func (c *Crawler) enqueueLink(l Link) {
	if c.cancelled() || c.atLinkLimit() {
		return
	}

	if _, loaded := c.visited.LoadOrStore(l.URL, true); !loaded {
		c.visitedCount.Add(1)
		c.stats.RecordLink()
		c.wg.Add(1)

		select {
		case c.linkCh <- l:
		case <-c.requestContext().Done():
			// Cancelled while blocked on a full queue: undo the WaitGroup
			// increment, otherwise Run's wg.Wait never completes. The link
			// stays marked visited, so it is not re-queued on a resumed crawl.
			c.wg.Done()
		}
	}
}

// atLinkLimit reports whether the number of unique links already queued has
// reached the configured maximum, bounding memory use on very large sites. It
// logs a one-time warning when the limit is first reached.
func (c *Crawler) atLinkLimit() bool {
	if c.visitedCount.Load() >= int64(c.cfg.MaxLinks) {
		if c.capLogged.CompareAndSwap(false, true) {
			log.Printf("reached the maximum of %d unique links; stopping discovery of new links", c.cfg.MaxLinks)
		}
		return true
	}

	return false
}

// reportError records a broken link in the stats and sends it to the resultCh
// channel. mimeType is the response's MIME type, or empty when no response was
// received.
func (c *Crawler) reportError(link Link, mimeType string, statusCode ErrorCode, errMsg string) {
	mimeType = normalizeMime(mimeType)
	c.stats.RecordError(mimeType, statusCode)

	c.resultCh <- BrokenLink{
		sourcePage: link.SourcePage,
		mimeType:   mimeType,
		brokenURL:  link.URL,
		statusCode: statusCode,
		errorMsg:   errMsg,
		linkName:   link.LinkName,
		selector:   link.Selector,
		broken:     true,
	}
}

// reportVisited emits a CSV row for a successfully visited link. It is a no-op
// unless -log-all is enabled; it does not affect error stats or broken logs.
func (c *Crawler) reportVisited(link Link, mimeType string, statusCode int) {
	if c.cfg == nil || !c.cfg.LogAll {
		return
	}
	if c.resultCh == nil {
		return
	}

	c.resultCh <- BrokenLink{
		sourcePage: link.SourcePage,
		mimeType:   normalizeMime(mimeType),
		brokenURL:  link.URL,
		statusCode: ErrorCode(statusCode),
		linkName:   link.LinkName,
		selector:   link.Selector,
		broken:     false,
	}
}

// isAllowed determines if a given URL is permitted based on allowed and excluded URL prefix lists.
func (c *Crawler) isAllowed(targetURL string) bool {
	target, err := url.Parse(targetURL)
	if err != nil {
		return false
	}

	for i := range c.cfg.excludedURL {
		if urlMatchesPrefix(target, &c.cfg.excludedURL[i]) {
			return false
		}
	}

	for i := range c.cfg.allowedURL {
		if urlMatchesPrefix(target, &c.cfg.allowedURL[i]) {
			return true
		}
	}

	return false
}

// processRendered is the Chrome-based counterpart of process: it navigates with
// Chrome (reusing persisted cookies/login) so JavaScript-generated pages and
// authenticated intranet content are rendered before links are extracted.
func (c *Crawler) processRendered(link Link) {
	if c.browser == nil {
		c.reportError(link, "", errCodeRequestFailed, "chrome renderer not available")
		return
	}
	if c.cancelled() {
		return
	}

	if c.cfg.Verbose {
		log.Printf("Crawling: %s", sanitizeLog(link.URL))
	}

	if c.cfg.NoExternal && !c.isAllowed(link.URL) {
		return
	}

	wantHTML := link.Follow
	res, err := c.browser.Fetch(link.URL, wantHTML)
	if err != nil {
		if c.cancelled() {
			return
		}
		c.reportError(link, "", errCodeRequestFailed, err.Error())
		return
	}

	mimeType := c.mimeType(res.contentType)
	statusCode := res.statusCode
	if statusCode == http.StatusTooManyRequests {
		c.reportVisited(link, mimeType, statusCode)
		c.rateLimiter.Decrease()
		return
	}
	if statusCode >= 400 {
		c.reportError(link, mimeType, ErrorCode(statusCode), statusMessage(ErrorCode(statusCode)))
		return
	}

	if statusCode >= 300 && statusCode < 400 {
		c.reportVisited(link, mimeType, statusCode)
		return
	}

	c.stats.RecordMime(mimeType)
	c.reportVisited(link, mimeType, statusCode)

	if !link.Follow {
		return
	}

	if !c.isAllowed(link.URL) {
		return
	}

	if mimeType == "text/html" || strings.Contains(res.body, "<html") {
		page := NewHTMLPage(c, strings.NewReader(res.body), link.URL)
		page.ExtractLinks()
	} else if link.SourcePage == "" {
		c.reportError(link, mimeType, ErrorCode(statusCode), "initial URL is not an HTML page")
	}
}
