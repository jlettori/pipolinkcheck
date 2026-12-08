package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

func TestLoginThenFetchRegression(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/login" {
			http.SetCookie(w, &http.Cookie{Name: "auth", Value: "yes", Path: "/"})
		}
		if r.URL.Path == "/protected" {
			if _, err := r.Cookie("auth"); err != nil {
				w.WriteHeader(http.StatusUnauthorized)
			}
		}
		_, _ = w.Write([]byte("<html><body>ok</body></html>"))
	}))
	defer server.Close()
	r, err := newBrowserRenderer(context.Background(), t.TempDir(), false, 1, false, "", chromedp.NoSandbox)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.wait = 0
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.WaitForLogin(ctx, server.URL+"/login", func(u string) bool { return strings.HasPrefix(u, server.URL) }); err != nil {
		t.Fatal(err)
	}
	res, err := r.Fetch(server.URL+"/protected", true)
	if err != nil {
		t.Fatalf("fetch after login: %v", err)
	}
	if res.statusCode != http.StatusOK {
		t.Fatalf("status = %d", res.statusCode)
	}
}

func TestInterruptedLoginThenFetchRegression(t *testing.T) {
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/login" {
			started <- struct{}{}
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte("<html><body>ok</body></html>"))
	}))
	defer server.Close()
	r, err := newBrowserRenderer(context.Background(), t.TempDir(), false, 1, false, "", chromedp.NoSandbox)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.wait = 0
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- r.WaitForLogin(ctx, server.URL+"/login", func(u string) bool { return strings.HasPrefix(u, server.URL) })
	}()
	<-started
	cancel()
	<-done
	res, err := r.Fetch(server.URL+"/protected", true)
	if err != nil {
		t.Fatalf("fetch after login cancellation: %v", err)
	}
	if res.statusCode != http.StatusOK {
		t.Fatalf("status = %d", res.statusCode)
	}
}

func TestHostSessionCookieSurvivesPersistenceRegression(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/login" {
			http.SetCookie(w, &http.Cookie{Name: "__Host-auth", Value: "secret", Path: "/", Secure: true, HttpOnly: true})
		}
		if r.URL.Path == "/protected" {
			if _, err := r.Cookie("__Host-auth"); err != nil {
				w.WriteHeader(http.StatusUnauthorized)
			}
		}
		_, _ = w.Write([]byte("<html><body>ok</body></html>"))
	}))
	defer server.Close()
	profile := t.TempDir()
	r, err := newBrowserRenderer(context.Background(), profile, false, 1, true, "", chromedp.NoSandbox)
	if err != nil {
		t.Fatal(err)
	}
	r.wait = 0
	if _, err := r.Fetch(server.URL+"/login", true); err != nil {
		t.Fatal(err)
	}
	r.Close()
	r, err = newBrowserRenderer(context.Background(), profile, false, 1, true, "", chromedp.NoSandbox)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.wait = 0
	res, err := r.Fetch(server.URL+"/protected", true)
	if err != nil {
		t.Fatal(err)
	}
	if res.statusCode != http.StatusOK {
		t.Fatalf("status after restart = %d", res.statusCode)
	}
}

func TestLoginSessionStorageAvailableToCrawlRegression(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/login" {
			_, _ = w.Write([]byte(`<html><body><script>sessionStorage.setItem("auth", "secret")</script></body></html>`))
			return
		}
		_, _ = w.Write([]byte(`<html><body><script>document.body.innerText = sessionStorage.getItem("auth") || "missing"</script></body></html>`))
	}))
	defer server.Close()
	if tabs := effectiveRenderTabs(false, 4); tabs != 4 {
		t.Fatalf("headless render tabs = %d, want 4", tabs)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	headless, err := newBrowserRenderer(ctx, t.TempDir(), false, 4, false, "", chromedp.NoSandbox)
	if err != nil {
		t.Fatal(err)
	}
	headless.wait = 0
	if err := headless.WaitForLogin(ctx, server.URL+"/login", func(u string) bool { return strings.HasPrefix(u, server.URL) }); err != nil {
		headless.Close()
		t.Fatal(err)
	}
	missing, err := headless.Fetch(server.URL+"/protected", true)
	if err != nil {
		headless.Close()
		t.Fatal(err)
	}
	headless.Close()
	if !strings.Contains(missing.body, ">missing<") {
		t.Fatalf("four-tab crawl unexpectedly retained sessionStorage: %s", missing.body)
	}

	tabs := effectiveRenderTabs(true, 4)
	if tabs != 1 {
		t.Fatalf("headed render tabs = %d, want 1", tabs)
	}
	// Keep Chrome headless for CI while using the headed-mode tab count.
	r, err := newBrowserRenderer(ctx, t.TempDir(), false, tabs, false, "", chromedp.NoSandbox)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.wait = 0
	if err := r.WaitForLogin(ctx, server.URL+"/login", func(u string) bool { return strings.HasPrefix(u, server.URL) }); err != nil {
		t.Fatal(err)
	}
	res, err := r.Fetch(server.URL+"/protected", true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.body, ">secret<") {
		t.Fatalf("login sessionStorage not available: %s", res.body)
	}
}
