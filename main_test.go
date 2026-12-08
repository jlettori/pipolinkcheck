package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

func newLifecycleCrawler(t *testing.T, ctx context.Context, cfg *Config) (*Crawler, *browserRenderer) {
	t.Helper()
	if ctx == nil {
		ctx = context.Background()
	}
	renderer, err := newBrowserRenderer(ctx, "", false, 1, false, "", chromedp.NoSandbox)
	if err != nil {
		t.Fatalf("newBrowserRenderer() error = %v", err)
	}
	renderer.wait = 0
	t.Cleanup(renderer.Close)

	rw, err := newResultWriter(cfg.OutputFile)
	if err != nil {
		t.Fatalf("newResultWriter() error = %v", err)
	}
	crawler := newCrawler(ctx, cfg, rw)
	crawler.browser = renderer
	crawler.browserOwned = true
	return crawler, renderer
}

func lifecycleConfig(t *testing.T, baseURL string) *Config {
	t.Helper()
	cfg := defaultConfig()
	cfg.BaseURL = baseURL
	cfg.Workers = 2
	cfg.MaxReqs = 20
	cfg.OutputFile = filepath.Join(t.TempDir(), "links.csv")
	cfg.LogAll = true
	cfg, err := NewConfigWithOptions(cfg)
	if err != nil {
		t.Fatalf("NewConfigWithOptions() error = %v", err)
	}
	return cfg
}

func TestFinishCrawlKeepsHeadedBrowserOpenUntilClosed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, "<html><body>done</body></html>")
	}))
	defer server.Close()

	cfg := lifecycleConfig(t, server.URL)
	cfg.Headed = true
	crawler, renderer := newLifecycleCrawler(t, context.Background(), cfg)
	if err := crawler.Run(); err != nil {
		t.Fatalf("Crawler.Run() error = %v", err)
	}

	finished := make(chan error, 1)
	go func() { finished <- finishCrawl(context.Background(), crawler, true, nil) }()
	select {
	case err := <-finished:
		t.Fatalf("finishCrawl() returned before Chrome closed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	for _, path := range []string{cfg.OutputFile, cfg.SummaryFile} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("output %q is not available while Chrome remains open: %v", path, err)
		}
	}
	output, err := os.ReadFile(cfg.OutputFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(output), server.URL) {
		t.Errorf("CSV output does not contain crawled URL %q", server.URL)
	}

	renderer.Close()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("finishCrawl() error after Chrome closed = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finishCrawl() did not return after Chrome closed")
	}
}

func TestFinishCrawlInterruptAfterSuccessClosesChromeWithoutFailing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, "<html><body>done</body></html>")
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cfg := lifecycleConfig(t, server.URL)
	cfg.Headed = true
	crawler, renderer := newLifecycleCrawler(t, ctx, cfg)
	if err := crawler.Run(); err != nil {
		cancel()
		t.Fatalf("Crawler.Run() error = %v", err)
	}

	finished := make(chan error, 1)
	go func() { finished <- finishCrawl(ctx, crawler, true, nil) }()
	select {
	case err := <-finished:
		cancel()
		t.Fatalf("finishCrawl() returned before interruption: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("finishCrawl() error after post-crawl interrupt = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finishCrawl() did not return after interruption")
	}
	if err := renderer.WaitForClose(context.Background()); err != nil {
		t.Errorf("Chrome was not closed after interruption: %v", err)
	}
}

func TestFinishCrawlClosesBrowserWhenNotRetained(t *testing.T) {
	crawlErr := errors.New("crawl failed")
	tests := []struct {
		name    string
		headed  bool
		runErr  error
		wantErr error
	}{
		{name: "headless success"},
		{name: "headed failure", headed: true, runErr: crawlErr, wantErr: crawlErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := lifecycleConfig(t, "https://example.test/")
			crawler, renderer := newLifecycleCrawler(t, context.Background(), cfg)
			err := finishCrawl(context.Background(), crawler, tt.headed, tt.runErr)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("finishCrawl() error = %v, want %v", err, tt.wantErr)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := renderer.WaitForClose(ctx); err != nil {
				t.Errorf("Chrome was not closed: %v", err)
			}
		})
	}
}

func TestWaitForEnterCancellation(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { waitForEnter(ctx, r); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stdin wait did not return after cancellation")
	}
}

func TestWaitForEnterInput(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	done := make(chan struct{})
	go func() { waitForEnter(context.Background(), r); close(done) }()
	_, _ = fmt.Fprintln(w, "")
	_ = w.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stdin wait did not return after Enter")
	}
}

func TestReadEnterRequiresNewline(t *testing.T) {
	if !readEnter(strings.NewReader("\n")) {
		t.Fatal("newline was not recognized as Enter")
	}
	for _, input := range []string{"", "text without newline"} {
		if readEnter(strings.NewReader(input)) {
			t.Errorf("input %q was recognized as Enter", input)
		}
	}
}

func TestWaitForEnterEOFDoesNotOverride(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		waitForEnter(ctx, strings.NewReader(""))
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("EOF released the Enter wait")
	case <-time.After(25 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stdin wait did not return after cancellation")
	}
}

func TestSecondInterruptTerminates(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not support sending os.Interrupt to another process")
	}
	if os.Getenv("INTERRUPT_HELPER") == "1" {
		ctx, stop := interruptContext()
		defer stop()
		fmt.Println("ready")
		<-ctx.Done()
		fmt.Println("cancelled")
		select {}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSecondInterruptTerminates$")
	cmd.Env = append(os.Environ(), "INTERRUPT_HELPER=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || scanner.Text() != "ready" {
		t.Fatal("helper not ready")
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() || scanner.Text() != "cancelled" {
		t.Fatal("first interrupt did not cancel context")
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	if ctx.Err() != nil {
		t.Fatal("second interrupt did not terminate process")
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("expected signal termination, got %v", err)
	}
	status := exitErr.Sys().(syscall.WaitStatus)
	if !status.Signaled() || status.Signal() != syscall.SIGINT {
		t.Fatalf("expected SIGINT termination, got %v", status)
	}
}
