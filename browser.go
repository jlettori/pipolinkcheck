package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"
)

const (
	// sessionCookieTTL is how long a session cookie is kept alive once it has
	// been made persistent. SAML/SSO providers normally issue session cookies,
	// which Chrome discards when the browser exits; giving them an expiry lets
	// a manual login survive the next run.
	sessionCookieTTL = 30 * 24 * time.Hour
	// cookieSaveInterval throttles the periodic save performed while crawling,
	// so a login is kept even when the crawl is interrupted before Close runs.
	cookieSaveInterval = 15 * time.Second
	// shutdownTimeout bounds the graceful browser shutdown before it is forced.
	shutdownTimeout = 10 * time.Second
	// loginPollInterval is how often WaitForLogin checks the active page.
	loginPollInterval = 500 * time.Millisecond
	// loginSettleDelay is how long the page must stay in scope, fully loaded,
	// before the login is considered complete. It keeps an intermediate
	// redirect within the site from starting the crawl too early.
	loginSettleDelay = time.Second
	// renderSettleDelay is how long a rendered page is given for JavaScript to
	// settle before its HTML is read for links.
	renderSettleDelay = 1500 * time.Millisecond
	// fetchTimeout bounds operations for one fetch after tab acquisition.
	fetchTimeout = 30 * time.Second
)

// browserTab is one Chrome tab. Each tab has its own chromedp context: a
// context is not safe for concurrent Run calls, but contexts sharing a browser
// run in separate tabs and can be used in parallel. The tab pool guarantees a
// tab is borrowed by at most one Fetch at a time.
type browserTab struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// browserRenderer drives a Chrome/Chromium instance for pages that need
// JavaScript rendering or authenticated (SAML) sessions. Navigations run in a
// pool of tabs so several pages can render concurrently, while all tabs share
// the same browser process, profile, and login session.
type browserRenderer struct {
	tabs      chan *browserTab // idle tabs; Fetch borrows one and returns it when done.
	primary   *browserTab      // tab that owns the browser process.
	extra     []*browserTab    // additional tabs, cancelled individually on shutdown.
	alloc     context.CancelFunc
	profile   string        // user data dir, or empty for a throwaway profile.
	saveMu    sync.Mutex    // serialises cookie persistence and guards lastSave.
	lastSave  time.Time     // when session cookies were last persisted.
	done      chan struct{} // closed by Close to unblock waiting Fetch calls.
	closeOnce sync.Once
	wait      time.Duration
}

// newBrowserRenderer starts Chrome with an optional persistent user data dir
// and a pool of tabs for concurrent navigations. headed=true keeps a visible
// window so a user can complete a manual login and uses one tab to preserve
// tab-scoped authentication state. tabs defaults to defaultRenderTabs when
// non-positive. insecureTLS maps to
// Chrome's ignore-certificate-errors flag; a non-empty userAgent overrides
// Chrome's User-Agent header. extraOpts are appended to the allocator options,
// letting callers such as the test harness override environment-specific
// defaults (e.g. chromedp.NoSandbox on Linux CI runners).
func newBrowserRenderer(parent context.Context, profile string, headed bool, tabs int, insecureTLS bool, userAgent string, extraOpts ...chromedp.ExecAllocatorOption) (*browserRenderer, error) {
	if parent == nil {
		parent = context.Background()
	}
	tabs = effectiveRenderTabs(headed, tabs)

	opts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	if profile != "" {
		opts = append(opts, chromedp.UserDataDir(profile))
	}
	if headed {
		opts = append(opts, chromedp.Flag("headless", false))
	}
	if insecureTLS {
		opts = append(opts, chromedp.Flag("ignore-certificate-errors", true))
	}
	if userAgent != "" {
		opts = append(opts, chromedp.UserAgent(userAgent))
	}
	opts = append(opts, chromedp.Flag("disable-gpu", true))
	opts = append(opts, extraOpts...)

	allocCtx, allocCancel := chromedp.NewExecAllocator(parent, opts...)
	primaryCtx, primaryCancel := chromedp.NewContext(allocCtx)

	// The first Run starts the browser process; child contexts created from
	// this one afterwards open additional tabs in that same browser.
	if _, err := chromedp.Run(primaryCtx, chromedp.Navigate("about:blank")); err != nil {
		primaryCancel()
		allocCancel()
		return nil, fmt.Errorf("start chrome: %w", err)
	}

	r := &browserRenderer{
		tabs:    make(chan *browserTab, tabs),
		primary: &browserTab{ctx: primaryCtx, cancel: primaryCancel},
		alloc:   allocCancel,
		profile: profile,
		done:    make(chan struct{}),
		wait:    renderSettleDelay,
	}
	r.tabs <- r.primary

	for range tabs - 1 {
		// By default chromedp gives each new context its own window. Opening
		// the extra contexts as tabs in the existing window matches what
		// -render-tabs promises and keeps headed mode to a single window.
		ctx, cancel := chromedp.NewContext(primaryCtx, chromedp.WithNewWindow(false))
		if _, err := chromedp.Run(ctx, chromedp.Navigate("about:blank")); err != nil {
			cancel()
			r.Close()
			return nil, fmt.Errorf("start chrome tab: %w", err)
		}
		tab := &browserTab{ctx: ctx, cancel: cancel}
		r.extra = append(r.extra, tab)
		r.tabs <- tab
	}

	return r, nil
}

func effectiveRenderTabs(headed bool, tabs int) int {
	if tabs < 1 {
		tabs = defaultRenderTabs
	}
	if headed {
		return 1
	}
	return tabs
}

// Close saves the current login and shuts Chrome down gracefully. A graceful
// shutdown flushes cookies, localStorage and IndexedDB to the profile and marks
// it as cleanly closed, so the session is reusable on the next run.
func (r *browserRenderer) Close() {
	if r == nil {
		return
	}

	r.closeOnce.Do(func() {
		close(r.done)

		r.SaveSessionCookies()

		// Close the extra tabs before the primary one: cancelling the primary
		// context tears down the browser they rely on.
		for _, tab := range r.extra {
			tab.cancel()
		}

		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.primary.ctx), shutdownTimeout)
		defer cancel()
		if err := chromedp.Cancel(ctx); err != nil {
			log.Printf("chrome shutdown: %v", err)
		}
		r.primary.cancel()
		r.alloc()
	})
}

// WaitForClose blocks until Chrome's DevTools connection closes or ctx is
// cancelled. It does not close Chrome itself.
func (r *browserRenderer) WaitForClose(ctx context.Context) error {
	if r == nil || r.primary == nil {
		return fmt.Errorf("chrome renderer is not available")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	browserCtx := chromedp.FromContext(r.primary.ctx)
	if browserCtx == nil || browserCtx.Browser == nil || browserCtx.Browser.LostConnection == nil {
		return fmt.Errorf("chrome browser connection is not available")
	}

	select {
	case <-browserCtx.Browser.LostConnection:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *browserRenderer) connectionLost() bool {
	if r == nil || r.primary == nil {
		return true
	}
	select {
	case <-r.done:
		return true
	default:
	}
	if r.primary.ctx.Err() != nil {
		return true
	}
	browserCtx := chromedp.FromContext(r.primary.ctx)
	if browserCtx == nil || browserCtx.Browser == nil || browserCtx.Browser.LostConnection == nil {
		return true
	}
	select {
	case <-browserCtx.Browser.LostConnection:
		return true
	default:
		return false
	}
}

// SaveSessionCookies persists session cookies while Chrome is still
// connected, so a user closing a headed window does not lose the login.
func (r *browserRenderer) SaveSessionCookies() {
	if r == nil || r.primary == nil {
		return
	}

	r.saveMu.Lock()
	defer r.saveMu.Unlock()

	browserCtx := chromedp.FromContext(r.primary.ctx)
	if browserCtx == nil || browserCtx.Browser == nil {
		return
	}
	select {
	case <-browserCtx.Browser.LostConnection:
		return
	default:
	}
	r.saveSessionCookies(r.primary.ctx)
}

// saveSessionCookies rewrites session cookies with a future expiry so they
// survive the browser being closed. Other storage (localStorage, IndexedDB,
// Cache Storage) is already written to the profile by Chrome; session cookies
// are the only auth state Chrome normally drops on exit. Persistent cookies and
// opaque partitioned cookies are left untouched. The caller must hold r.saveMu.
func (r *browserRenderer) saveSessionCookies(ctx context.Context) {
	if r.profile == "" {
		return
	}

	// Detach from the parent context so a cancelled crawl can still flush the
	// login before the browser goes away; the timeout still bounds the call.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	res, err := chromedp.CallBrowser(ctx, storage.GetCookies, storage.GetCookiesParams{})
	if err != nil {
		log.Printf("save login: read cookies: %v", err)
		return
	}
	params := persistentCookieParams(res.Cookies, time.Now().Add(sessionCookieTTL))
	if len(params) == 0 {
		return
	}
	if _, err := chromedp.CallBrowser(ctx, storage.SetCookies, storage.SetCookiesParams{Cookies: params}); err != nil {
		log.Printf("save login: write cookies: %v", err)
	}
}

// maybeSaveSessionCookies persists the login at most once per
// cookieSaveInterval. It is called while a crawl is running so an interrupted
// run still keeps the session.
func (r *browserRenderer) maybeSaveSessionCookies(ctx context.Context) {
	if r.profile == "" {
		return
	}

	r.saveMu.Lock()
	defer r.saveMu.Unlock()

	if time.Since(r.lastSave) < cookieSaveInterval {
		return
	}
	r.lastSave = time.Now()
	r.saveSessionCookies(ctx)
}

// persistentCookieParams converts session cookies into cookie parameters that
// expire at the given time. Persistent and opaque partitioned cookies are
// skipped because they already survive restarts or cannot be re-set.
func persistentCookieParams(cookies []*network.Cookie, expires time.Time) []*network.CookieParam {
	exp := cdp.TimeSinceEpoch(expires.Unix())
	params := make([]*network.CookieParam, 0, len(cookies))
	for _, c := range cookies {
		if c == nil || !c.Session || c.PartitionKeyOpaque {
			continue
		}
		params = append(params, &network.CookieParam{
			Name:         c.Name,
			Value:        c.Value,
			Domain:       c.Domain,
			Path:         c.Path,
			Secure:       c.Secure,
			HTTPOnly:     c.HTTPOnly,
			SameSite:     c.SameSite,
			Expires:      exp,
			Priority:     c.Priority,
			SourceScheme: c.SourceScheme,
			SourcePort:   c.SourcePort,
			PartitionKey: c.PartitionKey,
		})
	}
	return params
}

// fetchResult holds the outcome of a Chrome navigation.
type fetchResult struct {
	statusCode  int
	contentType string
	body        string
	finalURL    string // URL after any redirects Chrome followed.
	group       string // group value extracted from the rendered page, or "".
}

// borrowTab returns an idle tab, blocking until one is available. It fails when
// the renderer is closed or ctx is cancelled.
func (r *browserRenderer) borrowTab(ctx context.Context) (*browserTab, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	select {
	case tab := <-r.tabs:
		return tab, nil
	case <-r.done:
		return nil, fmt.Errorf("chrome renderer is closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// releaseTab returns a borrowed tab to the pool. The channel has capacity for
// every tab, so this never blocks.
func (r *browserRenderer) releaseTab(tab *browserTab) {
	r.tabs <- tab
}

// pageState is the subset of document state used to detect a completed login.
type pageState struct {
	URL   string `json:"url"`
	Ready string `json:"ready"`
}

// currentPageState reports the tab's top-level URL and document.readyState.
func currentPageState(ctx context.Context) (pageState, error) {
	return chromedp.Run(ctx, chromedp.Evaluate[pageState](
		`({url: location.href, ready: document.readyState})`,
	))
}

// WaitForLogin navigates to targetURL and blocks until the page has returned to
// the crawl scope (inScope) and stayed there long enough to consider the SAML /
// SSO flow complete. It keeps the same tab for the whole wait so it observes
// the identity provider's redirects. An already-authenticated session returns
// almost immediately. Cancelling ctx (for example when the user presses Enter)
// stops the wait and returns ctx.Err().
func (r *browserRenderer) WaitForLogin(ctx context.Context, targetURL string, inScope func(string) bool) error {
	if r == nil {
		return fmt.Errorf("chrome renderer not available")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if inScope == nil {
		return fmt.Errorf("login scope predicate is nil")
	}

	tab, err := r.borrowTab(ctx)
	if err != nil {
		return err
	}
	defer r.releaseTab(tab)
	tabCtx, cancelTab := context.WithCancel(tab.ctx)
	defer cancelTab()
	stop := context.AfterFunc(ctx, cancelTab)
	defer stop()

	if _, err := chromedp.Run(tabCtx, chromedp.NavigateResponse(targetURL)); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("chrome navigate %s: %w", targetURL, err)
	}

	ticker := time.NewTicker(loginPollInterval)
	defer ticker.Stop()

	var (
		stableURL   string
		stableSince time.Time
	)
	for {
		// Evaluation can fail transiently while a redirect replaces the
		// execution context, so errors simply defer the decision to the next
		// poll instead of aborting the wait.
		state, err := currentPageState(tabCtx)
		inScopeNow := err == nil && inScope(state.URL) && state.Ready == "complete"

		if inScopeNow && state.URL == stableURL {
			if time.Since(stableSince) >= loginSettleDelay {
				return nil
			}
		} else if inScopeNow {
			stableURL = state.URL
			stableSince = time.Now()
		} else {
			stableURL = ""
			stableSince = time.Time{}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tab.ctx.Done():
			return tab.ctx.Err()
		case <-ticker.C:
		}
	}
}

// Fetch borrows an idle tab, navigates it to targetURL, and returns the final
// HTTP status, content type, and (for HTML pages) the rendered document. When
// every tab is busy it blocks until one is returned. A missing HTTP response
// or a failed HTML rendering operation is reported as an error.
func (r *browserRenderer) Fetch(targetURL string, wantHTML bool) (fetchResult, error) {
	return r.FetchWithGroup(targetURL, wantHTML, "", nil)
}

// FetchWithGroup behaves like Fetch and additionally extracts a group value
// from the rendered page: groupSelector picks the first matching element and
// groupMatcher extracts the value from its text. Passing no selector or no
// matcher leaves the group empty. Both are per-call so a renderer shared by
// concurrent crawls needs no mutable group state.
func (r *browserRenderer) FetchWithGroup(targetURL string, wantHTML bool, groupSelector string, groupMatcher *regexp.Regexp) (fetchResult, error) {
	return r.fetchWithContext(context.Background(), targetURL, wantHTML, groupSelector, groupMatcher)
}

func (r *browserRenderer) fetchWithContext(ctx context.Context, targetURL string, wantHTML bool, groupSelector string, groupMatcher *regexp.Regexp) (fetchResult, error) {
	return r.fetchWithTimeout(ctx, targetURL, wantHTML, groupSelector, groupMatcher, fetchTimeout)
}

func (r *browserRenderer) fetchWithTimeout(ctx context.Context, targetURL string, wantHTML bool, groupSelector string, groupMatcher *regexp.Regexp, timeout time.Duration) (fetchResult, error) {
	if r == nil {
		return fetchResult{}, fmt.Errorf("chrome renderer not available")
	}

	tab, err := r.borrowTab(ctx)
	if err != nil {
		return fetchResult{}, err
	}
	defer r.releaseTab(tab)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	defer r.maybeSaveSessionCookies(tab.ctx)
	tabCtx, cancelTab := context.WithCancel(tab.ctx)
	defer cancelTab()
	stop := context.AfterFunc(ctx, cancelTab)
	defer stop()

	resp, err := chromedp.Run(tabCtx, chromedp.NavigateResponse(targetURL))
	if err != nil {
		if ctx.Err() != nil {
			return fetchResult{}, ctx.Err()
		}
		return fetchResult{}, fmt.Errorf("chrome navigate %s: %w", targetURL, err)
	}

	if resp == nil || resp.Status == 0 {
		return fetchResult{}, fmt.Errorf("chrome navigate %s: no HTTP response status", targetURL)
	}
	status := int(resp.Status)
	contentType := resp.MimeType
	finalURL := targetURL
	if resp.URL != "" {
		finalURL = resp.URL
	}

	var html, group string
	if wantHTML && (contentType == "" || contentType == "text/html" || contentType == "application/xhtml+xml") {
		if err := chromedp.Do(tabCtx, chromedp.WaitReady("body")); err != nil {
			if ctx.Err() != nil {
				return fetchResult{}, ctx.Err()
			}
			return fetchResult{}, fmt.Errorf("chrome wait for body %s: %w", targetURL, err)
		}
		// Sleep for JS to settle, but wake immediately on cancellation.
		if r.wait > 0 {
			settle := time.NewTimer(r.wait)
			select {
			case <-settle.C:
			case <-tabCtx.Done():
				settle.Stop()
			}
		}
		// The selector is evaluated on the already-rendered page, so no extra
		// navigation is needed and the group reflects JavaScript-generated text.
		//
		// AtLeast(0) requires chromedp to report "no match" instead of polling
		// for the element: a query defaults to expecting one node and would
		// otherwise retry until the fetch timeout, turning every page that
		// legitimately lacks the selector (error pages, external pages) into a
		// 30-second stall that fails the fetch and lands in the CSV as a broken
		// link. The page settled above, so an absent element means "no group",
		// which is the documented outcome for an unmatched page.
		if groupSelector != "" && groupMatcher != nil {
			if text, err := chromedp.Run(tabCtx, chromedp.TextContent(chromedp.CSS(groupSelector), chromedp.AtLeast(0))); err == nil {
				group = groupFromText(text, groupMatcher)
			}
		}
		h, err := readHTML(tabCtx, targetURL)
		if err != nil {
			if ctx.Err() != nil {
				return fetchResult{}, ctx.Err()
			}
			return fetchResult{}, err
		}
		html = h
	}
	if err := ctx.Err(); err != nil {
		return fetchResult{}, err
	}

	if contentType == "" && html != "" {
		contentType = http.DetectContentType([]byte(html))
	}

	return fetchResult{
		statusCode:  status,
		contentType: contentType,
		body:        html,
		finalURL:    finalURL,
		group:       group,
	}, nil
}

func readHTML(ctx context.Context, targetURL string) (string, error) {
	html, err := chromedp.Run(ctx, chromedp.OuterHTML("html"))
	if err != nil {
		return "", fmt.Errorf("chrome read HTML %s: %w", targetURL, err)
	}
	return html, nil
}

// groupFromText extracts a group value from a selector's text using matcher.
// The first capture group wins when present; otherwise the whole match is used.
// No match or an empty capture leaves the group empty.
func groupFromText(text string, matcher *regexp.Regexp) string {
	if matcher == nil {
		return ""
	}
	match := matcher.FindStringSubmatch(text)
	if len(match) == 0 {
		return ""
	}
	value := match[0]
	if len(match) > 1 {
		value = match[1]
	}
	return strings.TrimSpace(value)
}
