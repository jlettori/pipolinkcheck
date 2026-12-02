package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

func TestFetchRejectsMissingNavigationResponse(t *testing.T) {
	_, err := mustNewBrowser(t).fetchWithTimeout(t.Context(), "about:blank", false, "", nil, 3*time.Second)
	if err == nil {
		t.Fatal("fetch without an HTTP response succeeded")
	}
}

func TestFetchReportsTabCancellationDuringRendering(t *testing.T) {
	served := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html><body>ready</body></html>"))
		served <- struct{}{}
	}))
	defer server.Close()

	ctx, cancel := chromedp.NewContext(mustNewBrowser(t).primary.ctx)
	defer cancel()
	if _, err := chromedp.Run(ctx, chromedp.Navigate("about:blank")); err != nil {
		t.Fatal(err)
	}
	r := &browserRenderer{tabs: make(chan *browserTab, 1), done: make(chan struct{}), wait: 2 * time.Second}
	r.tabs <- &browserTab{ctx: ctx, cancel: cancel}
	result := make(chan error, 1)
	go func() {
		_, err := r.fetchWithTimeout(context.Background(), server.URL, true, "", nil, 5*time.Second)
		result <- err
	}()
	<-served
	time.Sleep(300 * time.Millisecond)
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("fetch error = %v; want context cancellation", err)
	}
}

func TestReadHTMLReportsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(mustNewBrowser(t).primary.ctx)
	cancel()
	_, err := readHTML(ctx, "http://example.com")
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "chrome read HTML") {
		t.Fatalf("readHTML error = %v; want HTML read cancellation", err)
	}
}

func TestFetchReportsWaitReadyFailure(t *testing.T) {
	served := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><body><script>document.body.remove()</script></body></html>`))
		served <- struct{}{}
	}))
	defer server.Close()
	ctx, cancel := chromedp.NewContext(mustNewBrowser(t).primary.ctx)
	defer cancel()
	if _, err := chromedp.Run(ctx, chromedp.Navigate("about:blank")); err != nil {
		t.Fatal(err)
	}
	r := &browserRenderer{tabs: make(chan *browserTab, 1), done: make(chan struct{})}
	r.tabs <- &browserTab{ctx: ctx, cancel: cancel}
	result := make(chan error, 1)
	go func() {
		_, err := r.fetchWithTimeout(context.Background(), server.URL, true, "", nil, 5*time.Second)
		result <- err
	}()
	<-served
	time.Sleep(300 * time.Millisecond)
	cancel()
	if err := <-result; err == nil || !strings.Contains(err.Error(), "chrome wait for body") {
		t.Fatalf("fetch error = %v; want body readiness error", err)
	}
}

func TestFetchNonHTMLPreservesStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("not found"))
	}))
	defer server.Close()
	res, err := mustNewBrowser(t).fetchWithTimeout(t.Context(), server.URL, true, "", nil, 5*time.Second)
	if err != nil || res.statusCode != http.StatusNotFound || res.contentType != "text/plain" {
		t.Fatalf("fetch = %+v, %v; want plain text 404", res, err)
	}
}

func TestFetchContextCancelsWaitingForTab(t *testing.T) {
	r := &browserRenderer{tabs: make(chan *browserTab), done: make(chan struct{})}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := r.fetchWithContext(ctx, "http://example.com", false, "", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("fetchWithContext() = %v; want deadline exceeded", err)
	}
}

func TestFetchTimeoutStartsAfterTabAcquisition(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	shared := mustNewBrowser(t)
	tab, err := shared.borrowTab(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer shared.releaseTab(tab)
	r := &browserRenderer{tabs: make(chan *browserTab, 1), done: make(chan struct{})}
	result := make(chan error, 1)
	timeout := time.Second
	go func() {
		_, err := r.fetchWithTimeout(t.Context(), server.URL, false, "", nil, timeout)
		result <- err
	}()

	select {
	case err := <-result:
		t.Fatalf("fetch returned while waiting for a tab: %v", err)
	case <-time.After(timeout + 200*time.Millisecond):
	}
	r.releaseTab(tab)
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("fetch after tab acquisition: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("fetch did not complete after tab acquisition")
	}
}

func TestPersistentCookieParams(t *testing.T) {
	expires := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
	exp := cdp.TimeSinceEpoch(expires.Unix())
	partitionKey := &network.CookiePartitionKey{
		TopLevelSite:         "https://example.com",
		HasCrossSiteAncestor: false,
	}

	cookies := []*network.Cookie{
		nil,
		{
			Name:         "auth",
			Value:        "secret",
			Domain:       ".example.com",
			Path:         "/app",
			Secure:       true,
			HTTPOnly:     true,
			Session:      true,
			SameSite:     network.CookieSameSiteLax,
			Priority:     network.CookiePriorityHigh,
			SourceScheme: network.CookieSourceSchemeSecure,
			SourcePort:   443,
		},
		{
			Name:    "keep",
			Value:   "already-persistent",
			Session: false,
		},
		{
			Name:               "opaque",
			Value:              "cannot-reset",
			Session:            true,
			PartitionKeyOpaque: true,
		},
		{
			Name:         "partitioned",
			Value:        "partitioned-value",
			Domain:       "example.com",
			Path:         "/",
			Session:      true,
			PartitionKey: partitionKey,
		},
	}

	got := persistentCookieParams(cookies, expires)
	if len(got) != 2 {
		t.Fatalf("persistentCookieParams() returned %d params; want 2", len(got))
	}

	auth := got[0]
	if auth.Name != "auth" || auth.Value != "secret" {
		t.Errorf("first param = %s=%s; want auth=secret", auth.Name, auth.Value)
	}
	if auth.Domain != ".example.com" || auth.Path != "/app" {
		t.Errorf("first param domain/path = %s%s; want .example.com/app", auth.Domain, auth.Path)
	}
	if !auth.Secure || !auth.HTTPOnly {
		t.Errorf("first param secure/httpOnly = %v/%v; want true/true", auth.Secure, auth.HTTPOnly)
	}
	if auth.SameSite != network.CookieSameSiteLax {
		t.Errorf("first param sameSite = %v; want %v", auth.SameSite, network.CookieSameSiteLax)
	}
	if auth.Priority != network.CookiePriorityHigh {
		t.Errorf("first param priority = %v; want %v", auth.Priority, network.CookiePriorityHigh)
	}
	if auth.SourceScheme != network.CookieSourceSchemeSecure || auth.SourcePort != 443 {
		t.Errorf("first param source = %v:%d; want secure:443", auth.SourceScheme, auth.SourcePort)
	}
	if auth.Expires != exp {
		t.Errorf("first param expires = %v; want %v", auth.Expires, exp)
	}
	if auth.PartitionKey != nil {
		t.Errorf("first param partitionKey = %v; want nil", auth.PartitionKey)
	}

	partitioned := got[1]
	if partitioned.Name != "partitioned" {
		t.Errorf("second param name = %q; want partitioned", partitioned.Name)
	}
	if partitioned.PartitionKey != partitionKey {
		t.Errorf("second param partitionKey = %v; want %v", partitioned.PartitionKey, partitionKey)
	}
	if partitioned.Expires != exp {
		t.Errorf("second param expires = %v; want %v", partitioned.Expires, exp)
	}
}

func TestPersistentCookieParamsEmpty(t *testing.T) {
	if got := persistentCookieParams(nil, time.Now()); len(got) != 0 {
		t.Errorf("persistentCookieParams(nil) = %v; want empty", got)
	}

	persistentOnly := []*network.Cookie{{Name: "keep", Session: false}}
	if got := persistentCookieParams(persistentOnly, time.Now()); len(got) != 0 {
		t.Errorf("persistentCookieParams(persistent only) = %v; want empty", got)
	}
}

func TestGroupFromText(t *testing.T) {
	tests := []struct {
		name, text string
		matcher    *regexp.Regexp
		want       string
	}{
		{name: "first capture group", text: "Client ACME Corp", matcher: regexp.MustCompile(`Client (\w+)`), want: "ACME"},
		{name: "case insensitive and preserved", text: "client acme", matcher: regexp.MustCompile(`(?i)client\s+(\w+)`), want: "acme"},
		{name: "whole match when no capture group", text: "Client ACME", matcher: regexp.MustCompile(`(?i)ACME`), want: "ACME"},
		{name: "trimmed", text: "Client  ACME  ", matcher: regexp.MustCompile(`Client\s+(\w+)`), want: "ACME"},
		{name: "no match", text: "nothing here", matcher: regexp.MustCompile(`Client (\w+)`), want: ""},
		{name: "nil matcher", text: "Client ACME", matcher: nil, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := groupFromText(tt.text, tt.matcher); got != tt.want {
				t.Errorf("groupFromText(%q) = %q; want %q", tt.text, got, tt.want)
			}
		})
	}
}

func TestFetchWithGroupExtractsValueFromRenderedPage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><body><span id="client">Client ACME</span></body></html>`))
	}))
	defer server.Close()

	// Grouping is passed per call, so the shared renderer needs no group state.
	b := mustNewBrowser(t)

	matcher := regexp.MustCompile(`(?i)client\s+(\w+)`)
	res, err := b.FetchWithGroup(server.URL, true, "#client", matcher)
	if err != nil {
		t.Fatal(err)
	}
	if res.group != "ACME" {
		t.Errorf("group = %q; want %q", res.group, "ACME")
	}

	// A non-matching regex leaves the group empty rather than failing the fetch.
	res, err = b.FetchWithGroup(server.URL, true, "#client", regexp.MustCompile(`Client \d+`))
	if err != nil {
		t.Fatal(err)
	}
	if res.group != "" {
		t.Errorf("group = %q; want empty for a non-matching regex", res.group)
	}
}

// A page that does not contain the group selector must resolve immediately:
// chromedp queries poll until the node appears, so without AtLeast(0) such a
// page burned the entire fetch timeout and then failed the fetch.
func TestFetchWithGroupMissingSelectorReturnsRealStatusQuickly(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/missing" {
			w.WriteHeader(http.StatusNotFound)
		}
		w.Write([]byte(`<html><body><p>no group element here</p></body></html>`))
	}))
	defer server.Close()

	b := mustNewBrowser(t)
	matcher := regexp.MustCompile(`(?i)client\s+(\w+)`)

	tests := []struct {
		name       string
		url        string
		wantStatus int
	}{
		{name: "ok page without the selector", url: server.URL, wantStatus: http.StatusOK},
		{name: "404 page without the selector", url: server.URL + "/missing", wantStatus: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := time.Now()
			res, err := b.FetchWithGroup(tt.url, true, "#client", matcher)
			if err != nil {
				t.Fatalf("FetchWithGroup() = %v; want no error for a page lacking the selector", err)
			}
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Errorf("FetchWithGroup() took %v; want well under the %v fetch timeout", elapsed, fetchTimeout)
			}
			if res.statusCode != tt.wantStatus {
				t.Errorf("statusCode = %d; want %d (a blocked selector must not replace the real status)", res.statusCode, tt.wantStatus)
			}
			if res.group != "" {
				t.Errorf("group = %q; want empty for a page without the selector", res.group)
			}
		})
	}
}

func TestWaitForLoginReturnsWhenPageStaysInScope(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html><body>logged in</body></html>"))
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// A page that is already in scope is the common case for an existing
	// session: the wait must settle and return nil without user input.
	err := mustNewBrowser(t).WaitForLogin(ctx, server.URL, func(u string) bool {
		return strings.HasPrefix(u, server.URL)
	})
	if err != nil {
		t.Fatalf("WaitForLogin() = %v; want nil for an in-scope page", err)
	}
}

func TestWaitForLoginStopsOnCancellation(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html><body>identity provider</body></html>"))
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	timer := time.AfterFunc(100*time.Millisecond, cancel)
	defer timer.Stop()

	// The page never returns to scope (e.g. the user pressed Enter instead of
	// logging in), so cancellation is the only way out of the wait.
	err := mustNewBrowser(t).WaitForLogin(ctx, server.URL, func(string) bool { return false })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitForLogin() = %v; want context.Canceled", err)
	}
}
