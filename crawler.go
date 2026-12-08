package main

import (
	"context"
	"errors"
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
	ctx          context.Context // cancelled to abort the crawl; stops discovery and in-flight requests.
	runCtx       context.Context // derived context canceled when a worker encounters a store error.
	runCancel    context.CancelFunc
	cfg          *Config          // holds the crawl configuration.
	store        *crawlStore      // durable crawl state; nil only for isolated helper tests.
	storeErr     error            // crawl database initialization error.
	browser      *browserRenderer // Chrome renderer used for every page fetch.
	browserOwned bool             // true when this crawler owns browser and must close it.
	browserErr   error            // startup failure, if the renderer could not be created.
	rateLimiter  *RateLimiter     // throttles requests to the configured rate.
	resultW      *resultWriter    // writes broken-link records to the CSV output.
	stats        *Stats           // accumulates crawl counters.

	visited      sync.Map        // maps enqueued URLs to whether a follow has been scheduled.
	admissionMu  sync.Mutex      // serializes the limit check and unique link admission.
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
	Group      string // group value of the source page; empty when not configured or unmatched.
}

// NewCrawler creates a fully initialised Crawler from a Config, writing broken
// link results to the provided result writer. Cancelling ctx aborts the crawl:
// no further links are discovered and in-flight requests are cancelled.
// Crawler.Close closes resultW; the caller must not close it separately.
func NewCrawler(ctx context.Context, cfg *Config, resultW *resultWriter) *Crawler {
	c := newCrawler(ctx, cfg, resultW)
	c.openDefaultStore()
	if c.storeErr != nil {
		return c
	}
	complete, err := c.store.crawlComplete(context.Background())
	if err != nil {
		c.storeErr = err
		return c
	}
	if complete {
		return c
	}
	r, err := newBrowserRenderer(c.requestContext(), cfg.ChromeProfile, cfg.Headed, cfg.RenderTabs, cfg.InsecureTLS, cfg.UserAgent)
	if err != nil {
		c.browserErr = fmt.Errorf("failed to start Chrome renderer: %w", err)
	} else {
		c.browser = r
		c.browserOwned = true
	}
	return c
}

// NewCrawlerWithBrowser creates a Crawler that uses the provided shared Chrome
// renderer. Crawler.Close does NOT close browser; the caller retains ownership.
func NewCrawlerWithBrowser(ctx context.Context, cfg *Config, resultW *resultWriter, browser *browserRenderer) *Crawler {
	c := newCrawler(ctx, cfg, resultW)
	c.openDefaultStore()
	c.browser = browser
	c.browserOwned = false
	return c
}

func newCrawlerWithStore(ctx context.Context, cfg *Config, resultW *resultWriter, browser *browserRenderer, store *crawlStore) *Crawler {
	c := newCrawler(ctx, cfg, resultW)
	c.store = store
	c.browser = browser
	return c
}

func (c *Crawler) openDefaultStore() {
	store, _, err := openCrawlStore("", c.cfg)
	if err != nil {
		c.storeErr = err
		return
	}
	c.store = store
}

// newCrawler builds a Crawler with everything but the browser.
func newCrawler(ctx context.Context, cfg *Config, resultW *resultWriter) *Crawler {
	if ctx == nil {
		ctx = context.Background()
	}
	return &Crawler{
		ctx:         ctx,
		cfg:         cfg,
		rateLimiter: NewRateLimiter(cfg.MaxReqs),
		resultW:     resultW,
		stats:       NewStats(),
		linkCh:      make(chan Link, linkQueueSize),
		resultCh:    make(chan BrokenLink, resultsQueueSize),
		procSem:     make(chan struct{}, cfg.Workers*inFlightPerWorker),
	}
}

// Close releases the crawler's resources and returns any result writer error.
func (c *Crawler) Close() error {
	c.rateLimiter.Stop()
	if c.browser != nil && c.browserOwned {
		c.browser.Close()
	}
	var resultErr error
	if c.resultW != nil {
		if err := c.resultW.Close(); err != nil {
			resultErr = fmt.Errorf("failed to close result writer: %w", err)
		}
	}
	var storeErr error
	if c.store != nil {
		if err := c.store.Close(); err != nil {
			storeErr = fmt.Errorf("failed to close crawl database: %w", err)
		}
		c.store = nil
	}
	return errors.Join(resultErr, storeErr)
}

// Run starts the worker goroutines, seeds the crawl, and blocks until all links
// are processed. After Run returns the link and result channels are closed.
// It returns errors from cancellation, browser startup, and output. Results
// collected before cancellation are flushed before it returns.
func (c *Crawler) Run() error {
	if c.storeErr != nil {
		return c.storeErr
	}
	if c.store != nil {
		return c.runStored()
	}
	if c.browser == nil {
		if c.browserErr != nil {
			return errors.Join(c.requestContext().Err(), c.browserErr)
		}
		return errors.Join(c.requestContext().Err(), errors.New("chrome renderer not available"))
	}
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

	c.resultW.flush()
	var resultErr error
	if err := c.resultW.Err(); err != nil {
		resultErr = fmt.Errorf("result writer error: %w", err)
	}

	summaryFile, err := os.Create(c.cfg.SummaryFile)
	if err != nil {
		_ = c.stats.PrintCSV(os.Stdout)
		return errors.Join(c.requestContext().Err(), resultErr, fmt.Errorf("failed to create summary CSV file: %w", err))
	}

	summaryErr := c.stats.PrintCSV(io.MultiWriter(summaryFile, os.Stdout))
	closeErr := summaryFile.Close()
	if summaryErr != nil {
		summaryErr = fmt.Errorf("failed to write summary CSV file: %w", summaryErr)
	}
	if closeErr != nil {
		closeErr = fmt.Errorf("failed to close summary CSV file: %w", closeErr)
	}
	return errors.Join(c.requestContext().Err(), resultErr, summaryErr, closeErr)
}

type crawlTask struct {
	ctx         context.Context
	discoveries []Link
	results     []BrokenLink
	stats       map[string]crawlStatDelta
}

func newCrawlTask(ctx context.Context) *crawlTask {
	return &crawlTask{ctx: ctx, stats: make(map[string]crawlStatDelta)}
}

func (t *crawlTask) enqueueLink(link Link) {
	if t.ctx == nil || t.ctx.Err() == nil {
		t.discoveries = append(t.discoveries, link)
	}
}

func (t *crawlTask) addStat(group, metric, key string) {
	index := group + "\x00" + metric + "\x00" + key
	stat := t.stats[index]
	stat.Group, stat.Metric, stat.Key = group, metric, key
	stat.Value++
	t.stats[index] = stat
}

func (t *crawlTask) statDeltas() []crawlStatDelta {
	deltas := make([]crawlStatDelta, 0, len(t.stats))
	for _, stat := range t.stats {
		deltas = append(deltas, stat)
	}
	return deltas
}

func (c *Crawler) runStored() error {
	complete, err := c.store.crawlComplete(context.Background())
	if err != nil {
		return err
	}
	if complete {
		return nil
	}
	if c.browser == nil {
		if c.browserErr != nil {
			return errors.Join(c.requestContext().Err(), c.browserErr)
		}
		return errors.Join(c.requestContext().Err(), errors.New("chrome renderer not available"))
	}
	if err := c.requestContext().Err(); err != nil {
		return err
	}

	c.runCtx, c.runCancel = context.WithCancel(c.ctx)
	defer func() {
		c.runCancel()
		c.runCtx = nil
		c.runCancel = nil
	}()

	seed := Link{URL: c.cfg.BaseURL, Follow: true}
	if _, err := c.store.admitLink(c.runCtx, seed); err != nil {
		return err
	}
	log.Printf("Starting crawl on %s...", c.cfg.BaseURL)

	workerCount := c.cfg.Workers * inFlightPerWorker
	wake := make(chan struct{}, workerCount)
	done := make(chan struct{})
	var doneOnce sync.Once
	var workers sync.WaitGroup
	failures := make(chan error, workerCount)
	for range workerCount {
		workers.Add(1)
		go func() {
			defer workers.Done()
			c.runStoredWorker(wake, done, &doneOnce, failures)
		}()
	}
	workers.Wait()
	close(failures)
	var workerErr error
	for err := range failures {
		workerErr = errors.Join(workerErr, err)
	}
	if workerErr != nil {
		return workerErr
	}
	if err := c.ctx.Err(); err != nil {
		return err
	}
	counts, err := c.store.counts(context.Background())
	if err != nil {
		return err
	}
	if counts.Pending != 0 || counts.InProgress != 0 {
		return fmt.Errorf("crawl stopped with %d pending and %d in-progress work items", counts.Pending, counts.InProgress)
	}
	return c.store.setCrawlComplete(context.Background())
}

func (c *Crawler) runStoredWorker(wake chan struct{}, done chan struct{}, doneOnce *sync.Once, failures chan<- error) {
	fail := func(err error) {
		select {
		case failures <- err:
		default:
		}
		if c.runCancel != nil {
			c.runCancel()
		}
	}
	for c.requestContext().Err() == nil {
		work, err := c.store.claimWork(c.requestContext())
		if err != nil {
			fail(err)
			return
		}
		if work == nil {
			counts, err := c.store.counts(c.requestContext())
			if err != nil {
				fail(err)
				return
			}
			if counts.Pending > 0 {
				continue
			}
			if counts.InProgress == 0 {
				if err := c.store.setCrawlComplete(c.requestContext()); err != nil {
					fail(err)
					return
				}
				doneOnce.Do(func() { close(done) })
				return
			}
			select {
			case <-wake:
			case <-done:
				return
			case <-c.requestContext().Done():
				return
			}
			continue
		}

		task := newCrawlTask(c.requestContext())
		c.rateLimiter.WaitContext(c.requestContext())
		if c.requestContext().Err() == nil {
			c.safeProcessTask(task, work.Link)
		}
		if c.requestContext().Err() != nil {
			if err := c.store.retryWork(context.Background(), work.ID); err != nil {
				fail(err)
			}
			return
		}
		if c.browser.connectionLost() {
			err := fmt.Errorf("chrome browser connection lost while processing %s; work returned for retry", sanitizeLog(work.Link.URL))
			if retryErr := c.store.retryWork(context.Background(), work.ID); retryErr != nil {
				err = errors.Join(err, fmt.Errorf("retry interrupted work: %w", retryErr))
			}
			fail(err)
			return
		}
		admissions, err := c.store.commitWork(c.requestContext(), work.ID, task.discoveries, task.results, task.statDeltas())
		if err != nil {
			_ = c.store.retryWork(context.Background(), work.ID)
			fail(err)
			return
		}
		for _, admission := range admissions {
			if admission == admissionLimitReached && c.capLogged.CompareAndSwap(false, true) {
				log.Printf("reached the maximum of %d unique links; stopping discovery of new links", c.cfg.MaxLinks)
			}
		}
		select {
		case wake <- struct{}{}:
		default:
		}
	}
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
	if c.runCtx != nil {
		return c.runCtx
	}
	if c.ctx == nil {
		return context.Background()
	}

	return c.ctx
}

// cancelled reports whether the crawl has been aborted. A Crawler built without
// a context (as tests do when constructing one directly) is never cancelled.
func (c *Crawler) cancelled() bool {
	return c.requestContext().Err() != nil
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

	if c.cancelled() {
		return
	}
	c.rateLimiter.Wait()
	c.safeProcess(link)
}

// safeProcess runs processRendered, converting any panic into a recorded broken-link
// error so a single bad page neither crashes the crawl nor deadlocks wg.Wait.
func (c *Crawler) safeProcess(link Link) {
	c.safeProcessTask(nil, link)
}

func (c *Crawler) safeProcessTask(task *crawlTask, link Link) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic while processing %s: %v\n%s", sanitizeLog(link.URL), r, debug.Stack())
			c.reportErrorFor(task, link, "", errCodeProcessingPanic, fmt.Sprintf("panic: %v", r))
		}
	}()

	c.processRenderedTask(task, link)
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

// enqueueLink schedules each URL once as an asset and at most once as a page.
// It is a no-op once the context is cancelled, so an aborted crawl stops
// discovering new links instead of filling the queue with work nobody will do.
func (c *Crawler) enqueueLink(l Link) {
	c.admissionMu.Lock()
	if c.cancelled() {
		c.admissionMu.Unlock()
		return
	}

	if followed, loaded := c.visited.Load(l.URL); loaded {
		if !l.Follow || followed.(bool) {
			c.admissionMu.Unlock()
			return
		}
		c.visited.Store(l.URL, true)
	} else {
		if c.atLinkLimit() {
			c.admissionMu.Unlock()
			return
		}
		c.visited.Store(l.URL, l.Follow)
		c.visitedCount.Add(1)
		c.stats.For(l.Group).RecordLink()
	}
	c.wg.Add(1)
	c.admissionMu.Unlock()

	select {
	case c.linkCh <- l:
	case <-c.requestContext().Done():
		// Cancelled while blocked on a full queue: undo the WaitGroup
		// increment, otherwise Run's wg.Wait never completes. The link
		// stays marked visited, so it is not re-queued on a resumed crawl.
		c.wg.Done()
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
	c.stats.For(link.Group).RecordError(mimeType, statusCode)

	c.resultCh <- BrokenLink{
		sourcePage: link.SourcePage,
		mimeType:   mimeType,
		brokenURL:  link.URL,
		statusCode: statusCode,
		errorMsg:   errMsg,
		linkName:   link.LinkName,
		selector:   link.Selector,
		group:      link.Group,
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
		group:      link.Group,
		broken:     false,
	}
}

func (c *Crawler) reportExcluded(link Link, fetched bool) {
	if !c.cfg.LogExcluded || c.resultCh == nil {
		return
	}
	message := statusMessage(errCodeExcluded)
	if fetched {
		message += " (already fetched)"
	}
	c.resultCh <- BrokenLink{
		sourcePage: link.SourcePage,
		mimeType:   "unknown",
		brokenURL:  link.URL,
		statusCode: errCodeExcluded,
		errorMsg:   message,
		linkName:   link.LinkName,
		selector:   link.Selector,
		group:      link.Group,
	}
}

func (c *Crawler) reportErrorFor(task *crawlTask, link Link, mimeType string, statusCode ErrorCode, errMsg string) {
	if task == nil {
		c.reportError(link, mimeType, statusCode, errMsg)
		return
	}
	mimeType = normalizeMime(mimeType)
	task.addStat(link.Group, "error_mime", mimeType)
	task.addStat(link.Group, "error_status", fmt.Sprint(int(statusCode)))
	task.addStat(link.Group, "errors_total", "")
	task.results = append(task.results, BrokenLink{
		sourcePage: link.SourcePage,
		mimeType:   mimeType,
		brokenURL:  link.URL,
		statusCode: statusCode,
		errorMsg:   errMsg,
		linkName:   link.LinkName,
		selector:   link.Selector,
		group:      link.Group,
		broken:     true,
	})
}

func (c *Crawler) reportVisitedFor(task *crawlTask, link Link, mimeType string, statusCode int) {
	if task == nil {
		c.reportVisited(link, mimeType, statusCode)
		return
	}
	if c.cfg == nil || !c.cfg.LogAll {
		return
	}
	task.results = append(task.results, BrokenLink{
		sourcePage: link.SourcePage,
		mimeType:   normalizeMime(mimeType),
		brokenURL:  link.URL,
		statusCode: ErrorCode(statusCode),
		linkName:   link.LinkName,
		selector:   link.Selector,
		group:      link.Group,
	})
}

func (c *Crawler) reportExcludedFor(task *crawlTask, link Link, fetched bool) {
	if task == nil {
		c.reportExcluded(link, fetched)
		return
	}
	if c.cfg == nil || !c.cfg.LogExcluded {
		return
	}
	message := statusMessage(errCodeExcluded)
	if fetched {
		message += " (already fetched)"
	}
	task.results = append(task.results, BrokenLink{
		sourcePage: link.SourcePage,
		mimeType:   "unknown",
		brokenURL:  link.URL,
		statusCode: errCodeExcluded,
		errorMsg:   message,
		linkName:   link.LinkName,
		selector:   link.Selector,
		group:      link.Group,
	})
}

func (c *Crawler) recordMimeFor(task *crawlTask, group, mimeType string) {
	if task == nil {
		c.stats.For(group).RecordMime(mimeType)
		return
	}
	task.addStat(group, "mime", normalizeMime(mimeType))
}

func (c *Crawler) isExcluded(targetURL string) bool {
	target, err := url.Parse(targetURL)
	if err != nil {
		return false
	}
	for i := range c.cfg.excludedURL {
		if urlMatchesPrefix(target, &c.cfg.excludedURL[i]) {
			return true
		}
	}
	return false
}

// isAllowed determines if a given URL is permitted based on allowed and excluded URL prefix lists.
func (c *Crawler) isAllowed(targetURL string) bool {
	target, err := url.Parse(targetURL)
	if err != nil {
		return false
	}

	if c.isExcluded(targetURL) {
		return false
	}

	for i := range c.cfg.allowedURL {
		if urlMatchesPrefix(target, &c.cfg.allowedURL[i]) {
			return true
		}
	}

	return false
}

// processRendered is the only crawling process: it navigates with Chrome
// (reusing persisted cookies/login) so JavaScript-generated pages and
// authenticated intranet content are rendered before links are extracted.
func (c *Crawler) processRendered(link Link) {
	c.processRenderedTask(nil, link)
}

func (c *Crawler) processRenderedTask(task *crawlTask, link Link) {
	// Drop work once cancelled rather than reporting every remaining link as a
	// failed request, which would flood the CSV with rows caused by the abort.
	if c.cancelled() {
		return
	}
	if c.browser == nil {
		c.reportErrorFor(task, link, "", errCodeRequestFailed, "chrome renderer not available")
		return
	}

	if c.cfg.Verbose {
		log.Printf("Crawling: %s", sanitizeLog(link.URL))
	}

	if c.cfg.NoExternal && !c.isAllowed(link.URL) {
		if c.isExcluded(link.URL) {
			c.reportExcludedFor(task, link, false)
		}
		return
	}

	wantHTML := link.Follow
	res, err := c.browser.fetchWithContext(c.requestContext(), link.URL, wantHTML, c.cfg.GroupSelector, c.cfg.groupMatcher)
	if err != nil {
		if c.cancelled() {
			return
		}
		c.reportErrorFor(task, link, "", errCodeRequestFailed, err.Error())
		return
	}

	mimeType := c.mimeType(res.contentType)
	statusCode := res.statusCode
	if statusCode == http.StatusTooManyRequests {
		c.reportVisitedFor(task, link, mimeType, statusCode)
		c.rateLimiter.Decrease()
		return
	}
	if statusCode >= 400 {
		c.reportErrorFor(task, link, mimeType, ErrorCode(statusCode), statusMessage(ErrorCode(statusCode)))
		return
	}

	if statusCode >= 300 && statusCode < 400 {
		c.reportVisitedFor(task, link, mimeType, statusCode)
		return
	}

	if c.cfg.soft404URL != nil && c.isAllowed(link.URL) && res.finalURL != "" &&
		!samePageURL(link.URL, res.finalURL) && samePageURL(c.cfg.soft404URL.String(), res.finalURL) {
		c.reportErrorFor(task, link, mimeType, ErrorCode(statusCode), "redirected to soft-404 page: "+res.finalURL)
		return
	}

	if res.finalURL != "" && res.finalURL != link.URL && !c.isAllowed(res.finalURL) {
		if c.isExcluded(res.finalURL) {
			link.URL = res.finalURL
			c.reportExcludedFor(task, link, true)
		}
		return
	}

	c.recordMimeFor(task, link.Group, mimeType)
	if link.Follow && c.isExcluded(link.URL) {
		c.reportExcludedFor(task, link, true)
	}
	c.reportVisitedFor(task, link, mimeType, statusCode)

	if !link.Follow {
		return
	}

	if !c.isAllowed(link.URL) {
		return
	}

	if mimeType == "text/html" {
		pageGroup := link.Group
		if res.group != "" {
			pageGroup = res.group
		}
		pageURL := link.URL
		if res.finalURL != "" {
			pageURL = res.finalURL
		}
		var page *HTMLPage
		if task == nil {
			page = NewHTMLPageWithGroup(c, strings.NewReader(res.body), pageURL, pageGroup)
		} else {
			page = newHTMLPageWithLinkSink(strings.NewReader(res.body), pageURL, pageGroup, task.enqueueLink)
		}
		page.ExtractLinks()
	} else if link.SourcePage == "" {
		c.reportErrorFor(task, link, mimeType, ErrorCode(statusCode), "initial URL is not an HTML page")
	}
}
