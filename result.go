package main

import (
	"encoding/csv"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BrokenLink holds the data written to the CSV output for each checked resource.
// Broken links have broken=true; visited links emitted under -log-all have
// broken=false and no error message.
type BrokenLink struct {
	mimeType   string    // MIME type of the response, or "unknown" when no response was received.
	statusCode ErrorCode // HTTP status code, or an internal error code (1002-1003) when no response was received.
	sourcePage string    // page the link was found on.
	linkName   string    // visible text, or alt/title attribute, of the link.
	selector   string    // CSS-like path identifying the element's location on the page.
	brokenURL  string    // URL that was checked.
	errorMsg   string    // human-readable description of the failure (empty when not broken).
	group      string    // page-derived group value, or "" when not configured/unmatched.
	broken     bool      // true when the link failed validation; false for a merely visited link.
}

// resultWriter manages the output CSV file and writes checked-link records.
type resultWriter struct {
	file      *os.File       // underlying output CSV file.
	writer    *csv.Writer    // writes CSV rows to file.
	mu        sync.Mutex     // guards writer and err against concurrent access.
	done      chan struct{}  // closes to stop the periodic flush goroutine.
	flushWg   sync.WaitGroup // waits for the periodic flush goroutine to exit.
	closeOnce sync.Once      // makes Close idempotent.
	err       error          // first write/flush/close error encountered.
}

// newResultWriter opens the CSV file, writes the header, and returns a resultWriter.
func newResultWriter(filename string) (*resultWriter, error) {
	// #nosec G304 -- CLI tool: the output file path comes from the user's own command line.
	file, err := os.Create(filename)
	if err != nil {
		return nil, fmt.Errorf("failed to create CSV file: %w", err)
	}

	// Write UTF-8 BOM so Excel recognizes the encoding
	if _, err := file.Write([]byte{0xEF, 0xBB, 0xBF}); err != nil {
		_ = file.Close() // best-effort close on an error path
		return nil, fmt.Errorf("failed to write BOM: %w", err)
	}

	w := csv.NewWriter(file)
	w.Comma = csvSeparator

	err = w.Write([]string{"MIME Type", "Source Page", "Link Name", "Selector", "Link", "Status Code", "Error message", "Group"})
	if err != nil {
		_ = file.Close() // best-effort close on an error path
		return nil, fmt.Errorf("failed to write CSV header: %w", err)
	}
	w.Flush()

	if err := w.Error(); err != nil {
		_ = file.Close() // best-effort close on an error path
		return nil, fmt.Errorf("failed to flush CSV header: %w", err)
	}

	rw := &resultWriter{file: file, writer: w, done: make(chan struct{})}
	rw.flushWg.Add(1)
	go rw.periodicFlush()

	return rw, nil
}

// writeBrokenLink formats a checked link and buffers it as a CSV row.
func (rw *resultWriter) writeBrokenLink(bl BrokenLink) {
	status := strconv.Itoa(int(bl.statusCode))

	// Fields sourced from crawled HTML are attacker-controlled; escape
	// spreadsheet-formula cells to prevent CSV formula injection.
	fields := []string{
		sanitizeCSVCell(bl.mimeType),
		sanitizeCSVCell(bl.sourcePage),
		sanitizeCSVCell(bl.linkName),
		sanitizeCSVCell(bl.selector),
		sanitizeCSVCell(bl.brokenURL),
		status,
		sanitizeCSVCell(bl.errorMsg),
		sanitizeCSVCell(bl.group),
	}

	rw.mu.Lock()
	defer rw.mu.Unlock()
	if rw.err != nil {
		return
	}
	if err := rw.writer.Write(fields); err != nil {
		rw.err = err
	}
}

// csvCellReplacer strips line breaks and turns tabs into spaces so every CSV
// field stays on a single line.
var csvCellReplacer = strings.NewReplacer("\r\n", "", "\r", "", "\n", "", "\t", " ")

// sanitizeCSVCell neutralises spreadsheet formula injection by prefixing cells
// whose first non-space character is a formula character (= + - @), so payloads
// disguised with leading whitespace (e.g. "\t=1+1") cannot bypass the guard.
// CR/LF is removed so every field stays on a single line, and tabs are replaced
// with spaces.
func sanitizeCSVCell(s string) string {
	s = csvCellReplacer.Replace(s)
	if s == "" {
		return ""
	}

	trimmed := strings.TrimLeft(s, " ")
	if trimmed == "" {
		return s
	}

	switch trimmed[0] {
	case '=', '+', '-', '@':
		return "'" + s
	}

	return s
}

// periodicFlush flushes buffered CSV rows to disk at the configured interval.
func (rw *resultWriter) periodicFlush() {
	defer rw.flushWg.Done()

	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			rw.flush()
		case <-rw.done:
			return
		}
	}
}

// flush writes any buffered rows to the underlying file.
func (rw *resultWriter) flush() {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if rw.err != nil {
		return
	}
	rw.writer.Flush()
	if err := rw.writer.Error(); err != nil {
		rw.err = err
	}
}

// Err returns the first error encountered while writing, flushing, or closing.
func (rw *resultWriter) Err() error {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	return rw.err
}

// Close stops the flush goroutine, flushes remaining data, and closes the
// underlying file. It is safe to call more than once and returns the first
// storage error encountered, if any.
func (rw *resultWriter) Close() error {
	rw.closeOnce.Do(func() {
		close(rw.done)
		rw.flushWg.Wait()
		rw.flush()

		rw.mu.Lock()
		defer rw.mu.Unlock()
		if err := rw.file.Close(); err != nil && rw.err == nil {
			rw.err = err
		}
	})

	rw.mu.Lock()
	defer rw.mu.Unlock()
	return rw.err
}
