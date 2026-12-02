package main

import (
	"cmp"
	"encoding/csv"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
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
	groups          map[string]*Stats   // per-group counters; the empty group is the root itself.
}

// NewStats creates and returns a new Stats instance.
func NewStats() *Stats {
	return &Stats{
		resourcesByMime: make(map[string]int64),
		errorsByMime:    make(map[string]int64),
		errorsByStatus:  make(map[ErrorCode]int64),
		groups:          make(map[string]*Stats),
	}
}

// For returns the stats bucket for group. The empty group is the root, so
// crawls without grouping keep all counters in one place. Child buckets are
// created lazily and share no state with their siblings.
func (st *Stats) For(group string) *Stats {
	if group == "" {
		return st
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if child, ok := st.groups[group]; ok {
		return child
	}
	child := &Stats{
		resourcesByMime: make(map[string]int64),
		errorsByMime:    make(map[string]int64),
		errorsByStatus:  make(map[ErrorCode]int64),
		groups:          make(map[string]*Stats),
	}
	st.groups[group] = child
	return child
}

// statsSnapshot is a consistent copy of one bucket's counters.
type statsSnapshot struct {
	resources      map[string]int64
	links          int64
	errorsByMime   map[string]int64
	errorsByStatus map[ErrorCode]int64
	totalErrors    int64
}

// snapshot copies the counters while holding the bucket's lock.
func (st *Stats) snapshot() statsSnapshot {
	st.mu.Lock()
	defer st.mu.Unlock()
	return statsSnapshot{
		resources:      maps.Clone(st.resourcesByMime),
		links:          st.linksEnqueued,
		errorsByMime:   maps.Clone(st.errorsByMime),
		errorsByStatus: maps.Clone(st.errorsByStatus),
		totalErrors:    st.totalErrors,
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

	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, statsRule)
	_, _ = fmt.Fprintln(w, "CRAWL STATISTICS")
	_, _ = fmt.Fprintln(w, statsRule)

	printResourcesByMime(w, resources)
	printLinksEnqueued(w, linksEnqueued)
	printErrors(w, errorsByMime, errorsByStatus, totalErrors)

	_, _ = fmt.Fprintln(w, statsRule)
}

// PrintCSV writes a machine-readable summary to w, one row per counter with a
// Group column that is empty when no group selector was configured. Each group
// is written in sorted order, with the empty group first. It returns write errors.
func (st *Stats) PrintCSV(w io.Writer) error {
	st.mu.Lock()
	groups := make(map[string]*Stats, len(st.groups)+1)
	maps.Copy(groups, st.groups)
	groups[""] = st
	st.mu.Unlock()

	names := make([]string, 0, len(groups))
	for group := range groups {
		names = append(names, group)
	}
	slices.Sort(names)

	cw := csv.NewWriter(w)
	cw.Comma = csvSeparator
	_ = cw.Write([]string{"Group", "Section", "Key", "Count"})
	for _, group := range names {
		gcell := sanitizeCSVCell(group)
		snap := groups[group].snapshot()

		_ = cw.Write([]string{gcell, "Links enqueued", "", strconv.FormatInt(snap.links, 10)})
		for _, mime := range slices.Sorted(maps.Keys(snap.resources)) {
			if n := snap.resources[mime]; n != 0 {
				_ = cw.Write([]string{gcell, "Visited resources", sanitizeCSVCell(mime), strconv.FormatInt(n, 10)})
			}
		}
		for _, mime := range slices.Sorted(maps.Keys(snap.errorsByMime)) {
			if n := snap.errorsByMime[mime]; n != 0 {
				_ = cw.Write([]string{gcell, "Errors by MIME type", sanitizeCSVCell(mime), strconv.FormatInt(n, 10)})
			}
		}
		for _, code := range slices.Sorted(maps.Keys(snap.errorsByStatus)) {
			if n := snap.errorsByStatus[code]; n != 0 {
				_ = cw.Write([]string{gcell, "Errors by status code", strconv.Itoa(int(code)), strconv.FormatInt(n, 10)})
			}
		}
		_ = cw.Write([]string{gcell, "Total errors", "", strconv.FormatInt(snap.totalErrors, 10)})
	}
	cw.Flush()
	return cw.Error()
}

// printResourcesByMime prints the number of visited resources per MIME type.
func printResourcesByMime(w io.Writer, resources map[string]int64) {
	_, _ = fmt.Fprintln(w, "\nVisited resources by MIME type")
	total, width := printSortedCounts(w, resources)
	_, _ = fmt.Fprintf(w, "  %-*s %8d\n", labelWidth(width, "Total visited:"), "Total visited:", total)
}

// printLinksEnqueued prints the total number of enqueued links.
func printLinksEnqueued(w io.Writer, linksEnqueued int64) {
	_, _ = fmt.Fprintln(w, "\nLinks enqueued")
	width := labelWidth(0, "Total links:")
	_, _ = fmt.Fprintf(w, "  %-*s %8d\n", width, "Total links:", linksEnqueued)
}

// printErrors prints the breakdown of broken links by MIME type and by status code.
func printErrors(w io.Writer, errorsByMime map[string]int64, errorsByStatus map[ErrorCode]int64, totalErrors int64) {
	if totalErrors == 0 {
		_, _ = fmt.Fprintln(w, "\n0 broken link found.")
		return
	}

	_, _ = fmt.Fprintln(w, "\nErrors by MIME type")
	_, width := printSortedCounts(w, errorsByMime)
	width = labelWidth(width, "Total errors:")

	_, _ = fmt.Fprintln(w, "\nErrors by status code")
	printErrorsByStatus(w, errorsByStatus)

	_, _ = fmt.Fprintf(w, "\n  %-*s %8d\n", width, "Total errors:", totalErrors)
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
		_, _ = fmt.Fprintf(w, "  %-6d %-*s %8d\n", code, width, label, n)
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
		_, _ = fmt.Fprintf(w, "  %-*v %8d\n", width, k, n)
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
