package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// abortExitCode is the conventional shell status for a process terminated by
// SIGINT (128 + 2), used when an interrupt aborts the crawl.
const abortExitCode = 130

// Version is the build version. Release builds override it through
// -ldflags "-X main.Version=...".
var Version = "dev"

// main parses flags, initialises the crawler, and orchestrates the crawl lifecycle.
// An interrupt during the crawl aborts the run: results collected so far are
// flushed and the process exits non-zero. After a successful headed crawl, an
// interrupt only closes Chrome and exits normally.
func main() {
	cfg, err := NewConfig()
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage()
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "%v\n\n", err)
		printUsage()
		os.Exit(2)
	}

	// The first interrupt cancels the crawl so in-flight requests are dropped
	// and committed results are exported; a second interrupt is left to the
	// default handler, which kills the process immediately.
	ctx, stop := interruptContext()
	defer stop()

	if cfg.Login {
		renderer, err := newBrowserRenderer(ctx, cfg.ChromeProfile, true, 1, cfg.InsecureTLS, cfg.UserAgent)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to start Chrome: %v\n", err)
			os.Exit(1)
		}
		if _, err := renderer.Fetch(cfg.BaseURL, true); err != nil {
			fmt.Fprintf(os.Stderr, "failed to open base URL: %v\n", err)
		}
		fmt.Fprintln(os.Stderr, "Chrome opened. Complete login, then press Enter to save and close.")
		waitForEnter(ctx, os.Stdin)
		renderer.Close()
		if ctx.Err() != nil {
			os.Exit(abortExitCode)
		}
		os.Exit(0)
	}

	crawler := NewCrawler(ctx, cfg, nil)

	// A headed renderer is interactive: give the user time to complete a
	// SAML/SSO login before the crawl starts. The wait ends automatically once
	// Chrome lands back inside the crawl scope; pressing Enter still starts the
	// crawl by hand when completion cannot be detected.
	if cfg.Headed && crawler.browser != nil {
		waitForLogin(ctx, crawler, cfg)
	}

	runErr := crawler.Run()
	if err := finishCrawl(ctx, crawler, cfg.Headed, runErr); err != nil {
		fmt.Fprintf(os.Stderr, "crawl failed: %v\n", err)
		if ctx.Err() != nil {
			os.Exit(abortExitCode)
		}
		os.Exit(1)
	}
}

// finishCrawl flushes crawler resources and, after a successful headed crawl,
// keeps Chrome open until its window is closed or the process is interrupted.
func finishCrawl(ctx context.Context, crawler *Crawler, headed bool, runErr error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if crawler == nil {
		return errors.Join(runErr, errors.New("crawler is not available"))
	}

	browser := crawler.browser
	keepBrowserOpen := headed && runErr == nil && ctx.Err() == nil && browser != nil && crawler.browserOwned
	if keepBrowserOpen {
		browser.SaveSessionCookies()
		crawler.browserOwned = false
	}

	var exportErr error
	if crawler.store != nil && (runErr == nil || ctx.Err() != nil) {
		exportErr = exportCrawlReports(context.Background(), crawler.store, crawler.cfg, os.Stdout)
	}
	closeErr := crawler.Close()
	if err := errors.Join(runErr, exportErr, closeErr); err != nil {
		if keepBrowserOpen {
			browser.Close()
		}
		return err
	}

	if keepBrowserOpen {
		fmt.Fprintln(os.Stderr, "Crawl complete. Close Chrome or press Ctrl+C to exit.")
		if err := browser.WaitForClose(ctx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			browser.Close()
			return err
		}
		browser.Close()
	}
	return nil
}

func interruptContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-signals:
			signal.Stop(signals)
			cancel()
		case <-ctx.Done():
			signal.Stop(signals)
		}
	}()
	return ctx, func() {
		signal.Stop(signals)
		cancel()
	}
}

func waitForEnter(ctx context.Context, input io.Reader) {
	done := make(chan struct{})
	go func() {
		if readEnter(input) {
			close(done)
		}
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func readEnter(input io.Reader) bool {
	_, err := bufio.NewReader(input).ReadString('\n')
	return err == nil
}

// waitForLogin opens the base URL in the headed browser and returns as soon as
// the authentication flow lands back inside the crawl scope, so the crawl
// starts immediately after a SAML/SSO login. Pressing Enter remains a manual
// override for sites where completion cannot be detected.
func waitForLogin(ctx context.Context, crawler *Crawler, cfg *Config) {
	loginCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		waitForEnter(loginCtx, os.Stdin)
		if loginCtx.Err() == nil {
			cancel()
		}
	}()

	fmt.Fprintln(os.Stderr, "Log in if needed. The crawl starts automatically once authentication completes (or press Enter to start now).")
	switch err := crawler.browser.WaitForLogin(loginCtx, cfg.BaseURL, crawler.isAllowed); {
	case err == nil:
		fmt.Fprintln(os.Stderr, "Login detected, starting crawl.")
	case ctx.Err() != nil:
		// The crawl was interrupted; Run reports the cancellation.
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(os.Stderr, "Starting crawl.")
	default:
		fmt.Fprintf(os.Stderr, "login detection stopped: %v; starting crawl anyway.\n", err)
	}
}
