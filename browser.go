package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"runtime"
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
)

// browserRenderer drives a Chrome/Chromium instance for pages that need
// JavaScript rendering or authenticated (SAML) sessions. A single browser
// context is reused; Fetch serialises navigations with a mutex because a
// chromedp context is not safe for concurrent Run calls.
type browserRenderer struct {
	ctx      context.Context
	cancel   context.CancelFunc
	alloc    context.CancelFunc
	profile  string    // user data dir, or empty for a throwaway profile.
	lastSave time.Time // when session cookies were last persisted.
	mu       sync.Mutex
	wait     time.Duration
}

// newBrowserRenderer starts Chrome with an optional persistent user data dir.
// headed=true keeps a visible window so a user can complete a manual login.
func newBrowserRenderer(parent context.Context, profile string, headed bool) (*browserRenderer, error) {
	if parent == nil {
		parent = context.Background()
	}

	// Reusing a real user profile requires the browser not to be running, so
	// terminate any existing Chrome/Chromium processes before launching. A
	// throwaway profile (empty dir) needs no such interference.
	if profile != "" {
		killExistingChrome()
	}

	opts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	if profile != "" {
		opts = append(opts, chromedp.UserDataDir(profile))
	}
	if headed {
		opts = append(opts, chromedp.Flag("headless", false))
	}
	opts = append(opts, chromedp.Flag("disable-gpu", true))

	allocCtx, allocCancel := chromedp.NewExecAllocator(parent, opts...)
	taskCtx, taskCancel := chromedp.NewContext(allocCtx)

	if _, err := chromedp.Run(taskCtx, chromedp.Navigate("about:blank")); err != nil {
		taskCancel()
		allocCancel()
		return nil, fmt.Errorf("start chrome: %w", err)
	}

	return &browserRenderer{
		ctx:     taskCtx,
		cancel:  taskCancel,
		alloc:   allocCancel,
		profile: profile,
		wait:    1500 * time.Millisecond,
	}, nil
}

// Close saves the current login and shuts Chrome down gracefully. A graceful
// shutdown flushes cookies, localStorage and IndexedDB to the profile and marks
// it as cleanly closed, so the session is reusable on the next run.
func (r *browserRenderer) Close() {
	if r == nil {
		return
	}

	r.mu.Lock()
	r.saveSessionCookies(r.ctx)
	r.mu.Unlock()

	ctx, cancel := context.WithTimeout(r.ctx, shutdownTimeout)
	defer cancel()
	if err := chromedp.Cancel(ctx); err != nil {
		log.Printf("chrome shutdown: %v", err)
	}
	r.cancel()
	r.alloc()
}

// saveSessionCookies rewrites session cookies with a future expiry so they
// survive the browser being closed. Other storage (localStorage, IndexedDB,
// Cache Storage) is already written to the profile by Chrome; session cookies
// are the only auth state Chrome normally drops on exit. Persistent cookies and
// opaque partitioned cookies are left untouched. The caller must hold r.mu.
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
// run still keeps the session. The caller must hold r.mu.
func (r *browserRenderer) maybeSaveSessionCookies() {
	if r.profile == "" || time.Since(r.lastSave) < cookieSaveInterval {
		return
	}
	r.lastSave = time.Now()
	r.saveSessionCookies(r.ctx)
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
}

// Fetch navigates Chrome to targetURL and returns the final HTTP status,
// content type, and (for HTML pages) the rendered document. The status is never
// zero: it falls back to 200 when Chrome does not report one. When wantHTML is
// false the body is left empty to save work for asset checks.
func (r *browserRenderer) Fetch(targetURL string, wantHTML bool) (fetchResult, error) {
	if r == nil {
		return fetchResult{}, fmt.Errorf("chrome renderer not available")
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.maybeSaveSessionCookies()

	resp, err := chromedp.Run(r.ctx, chromedp.NavigateResponse(targetURL))
	if err != nil {
		return fetchResult{}, fmt.Errorf("chrome navigate %s: %w", targetURL, err)
	}

	status := 0
	contentType := ""
	if resp != nil {
		status = int(resp.Status)
		contentType = resp.MimeType
	}
	if status == 0 {
		status = http.StatusOK
	}

	var html string
	if wantHTML {
		if err := chromedp.Do(r.ctx, chromedp.WaitReady("body")); err != nil {
			// Non-HTML resources may not have a body; ignore.
		}
		time.Sleep(r.wait)
		if h, err := chromedp.Run(r.ctx, chromedp.OuterHTML("html")); err == nil {
			html = h
		}
	}

	if contentType == "" && html != "" {
		contentType = http.DetectContentType([]byte(html))
	}

	return fetchResult{
		statusCode:  status,
		contentType: contentType,
		body:        html,
	}, nil
}

// killExistingChrome terminates running Chrome/Chromium processes so their
// profile directory can be opened by the renderer.
func killExistingChrome() {
	switch runtime.GOOS {
	case "windows":
		for _, name := range []string{"chrome.exe", "chromium.exe"} {
			_ = exec.Command("taskkill", "/IM", name, "/F").Run()
		}
	default:
		for _, name := range []string{"chrome", "chromium", "google-chrome", "google-chrome-stable", "chromium-browser"} {
			_ = exec.Command("pkill", "-x", name).Run()
		}
	}
	time.Sleep(1 * time.Second)
}
