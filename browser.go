package main

import (
	"context"
	"fmt"
	"net/http"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/chromedp/chromedp"
)

// browserRenderer drives a Chrome/Chromium instance for pages that need
// JavaScript rendering or authenticated (SAML) sessions. A single browser
// context is reused; Fetch serialises navigations with a mutex because a
// chromedp context is not safe for concurrent Run calls.
type browserRenderer struct {
	ctx    context.Context
	cancel context.CancelFunc
	alloc  context.CancelFunc
	mu     sync.Mutex
	wait   time.Duration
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
		ctx:    taskCtx,
		cancel: taskCancel,
		alloc:  allocCancel,
		wait:   1500 * time.Millisecond,
	}, nil
}

// Close releases the browser process and its resources.
func (r *browserRenderer) Close() {
	if r == nil {
		return
	}
	r.cancel()
	r.alloc()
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
