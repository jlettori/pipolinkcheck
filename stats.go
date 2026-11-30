package main

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
)

const statsRule = "============================================================"

// Stats holds cumulative counters for the entire crawl.
type Stats struct {
	mu              sync.Mutex          // guards all the counters below against concurrent access.
	resourcesByMime map[string]int64    // visited resources per MIME type.
	linksEnqueued   int64               // total number of links enqueued.
	errorsByMime    map[string]int64    // broken links per response MIME type.
	errorsByStatus  map[ErrorCode]int64 // broken links per HTTP status code.
	totalErrors     int64               // total number of broken links found.
}

// NewStats creates and returns a new Stats instance.
func NewStats() *Stats {
	return &Stats{
		resourcesByMime: make(map[string]int64),
		errorsByMime:    make(map[string]int64),
		errorsByStatus:  make(map[ErrorCode]int64),
	}
}

// normalizeMime maps a missing response MIME type to a stable label.
func normalizeMime(mime string) string {
	if mime == "" {
		return "unknown"
	}
	return mime
}

// RecordMime increments the counter for the given MIME type (a visited resource).
func (st *Stats) RecordMime(mime string) {
	mime = normalizeMime(mime)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.resourcesByMime[mime]++
}

// RecordLink increments the total count of enqueued links.
func (st *Stats) RecordLink() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.linksEnqueued++
}

// RecordError increments the total error count, and tracks it by response MIME
// type and status code.
func (st *Stats) RecordError(mime string, statusCode ErrorCode) {
	mime = normalizeMime(mime)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.totalErrors++
	st.errorsByMime[mime]++
	st.errorsByStatus[statusCode]++
}

// Print writes a summary of the crawl to the given writer.
func (st *Stats) Print(w io.Writer) {
	st.mu.Lock()
	resources := maps.Clone(st.resourcesByMime)
	linksEnqueued := st.linksEnqueued
	errorsByMime := maps.Clone(st.errorsByMime)
	errorsByStatus := maps.Clone(st.errorsByStatus)
	totalErrors := st.totalErrors
	st.mu.Unlock()

	fmt.Fprintln(w)
	fmt.Fprintln(w, statsRule)
	fmt.Fprintln(w, "CRAWL STATISTICS")
	fmt.Fprintln(w, statsRule)

	printResourcesByMime(w, resources)
	printLinksEnqueued(w, linksEnqueued)
	printErrors(w, errorsByMime, errorsByStatus, totalErrors)

	fmt.Fprintln(w, statsRule)
}

// printResourcesByMime prints the number of visited resources per MIME type.
func printResourcesByMime(w io.Writer, resources map[string]int64) {
	fmt.Fprintln(w, "\nVisited resources by MIME type")
	total, width := printSortedCounts(w, resources)
	fmt.Fprintf(w, "  %-*s %8d\n", labelWidth(width, "Total visited:"), "Total visited:", total)
}

// printLinksEnqueued prints the total number of enqueued links.
func printLinksEnqueued(w io.Writer, linksEnqueued int64) {
	fmt.Fprintln(w, "\nLinks enqueued")
	width := labelWidth(0, "Total links:")
	fmt.Fprintf(w, "  %-*s %8d\n", width, "Total links:", linksEnqueued)
}

// printErrors prints the breakdown of broken links by MIME type and by status code.
func printErrors(w io.Writer, errorsByMime map[string]int64, errorsByStatus map[ErrorCode]int64, totalErrors int64) {
	if totalErrors == 0 {
		fmt.Fprintln(w, "\n0 broken link found.")
		return
	}

	fmt.Fprintln(w, "\nErrors by MIME type")
	_, width := printSortedCounts(w, errorsByMime)
	width = labelWidth(width, "Total errors:")

	fmt.Fprintln(w, "\nErrors by status code")
	printErrorsByStatus(w, errorsByStatus)

	fmt.Fprintf(w, "\n  %-*s %8d\n", width, "Total errors:", totalErrors)
}

// printErrorsByStatus prints the number of broken links per HTTP status code,
// sorted by status code, with a human-readable label for each known code.
func printErrorsByStatus(w io.Writer, errorsByStatus map[ErrorCode]int64) {
	keys := make([]ErrorCode, 0, len(errorsByStatus))
	for k := range errorsByStatus {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	width := 0
	for _, code := range keys {
		if errorsByStatus[code] == 0 {
			continue
		}
		if label := code.String(); !strings.HasPrefix(label, "ErrorCode(") {
			width = labelWidth(width, label)
		}
	}

	for _, code := range keys {
		n := errorsByStatus[code]
		if n == 0 {
			continue
		}
		label := ""
		if l := code.String(); !strings.HasPrefix(l, "ErrorCode(") {
			label = l
		}
		fmt.Fprintf(w, "  %-6d %-*s %8d\n", code, width, label, n)
	}
}

// printSortedCounts prints each non-zero counter of m sorted by its typed key K
// and returns the total count and the width of the widest key.
func printSortedCounts[K cmp.Ordered](w io.Writer, m map[K]int64) (int64, int) {
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	width := 0
	for _, k := range keys {
		if l := len(fmt.Sprint(k)); l > width {
			width = l
		}
	}

	total := int64(0)
	for _, k := range keys {
		n := m[k]
		if n == 0 {
			continue
		}
		total += n
		fmt.Fprintf(w, "  %-*v %8d\n", width, k, n)
	}
	return total, width
}

// labelWidth returns width widened as needed to accommodate the longest label,
// so that output columns expand to fit their widest entry.
func labelWidth(width int, labels ...string) int {
	for _, l := range labels {
		if len(l) > width {
			width = len(l)
		}
	}
	return width
}
