package main

import (
	"encoding/csv"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestNewResultWriterError(t *testing.T) {
	_, err := newResultWriter(t.TempDir() + "/no/such/dir/out.csv")
	if err == nil {
		t.Fatal("expected error from newResultWriter with invalid output path, got nil")
	}
}

func TestNewResultWriterWriteError(t *testing.T) {
	// /dev/full is a device whose every write fails with ENOSPC, exercising
	// the BOM-write error cleanup in newResultWriter. Skipped on platforms
	// that do not provide it.
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("/dev/full not available; cannot simulate write errors")
	}
	_, err := newResultWriter("/dev/full")
	if err == nil {
		t.Fatal("expected error writing to /dev/full, got nil")
	}
}

func TestPeriodicFlush(t *testing.T) {
	path := t.TempDir() + "/test_output.csv"
	rw, err := newResultWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()

	records, err := readCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("expected only the header row, got %d", len(records))
	}

	bl := BrokenLink{
		sourcePage: "https://example.com/page",
		mimeType:   "text/html",
		brokenURL:  "https://example.com/broken",
		statusCode: 404,
	}
	rw.writeBrokenLink(bl)

	time.Sleep(2 * flushInterval)

	records, err = readCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 rows (header + data) after periodic flush, got %d", len(records))
	}
	if records[1][4] != "https://example.com/broken" {
		t.Errorf("broken link = %q; want %q", records[1][4], "https://example.com/broken")
	}
}

func TestPeriodicFlushWritesMultipleRows(t *testing.T) {
	path := t.TempDir() + "/test_output.csv"
	rw, err := newResultWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()

	links := []BrokenLink{
		{sourcePage: "https://site1.com", mimeType: "text/html", brokenURL: "https://site1.com/a", statusCode: 404},
		{sourcePage: "https://site2.com", mimeType: "image/png", brokenURL: "https://site2.com/b.png", statusCode: 0, errorMsg: "connection reset"},
	}
	for _, bl := range links {
		rw.writeBrokenLink(bl)
	}

	time.Sleep(2 * flushInterval)

	records, err := readCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 3 {
		t.Fatalf("expected 3 rows after periodic flush, got %d", len(records))
	}
	if records[1][4] != "https://site1.com/a" || records[2][4] != "https://site2.com/b.png" {
		t.Errorf("unexpected rows after periodic flush: %v", records[1:])
	}
}

func TestNewResultWriter(t *testing.T) {
	path := t.TempDir() + "/test_output.csv"
	rw, err := newResultWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()

	if rw.file == nil {
		t.Fatal("file should not be nil")
	}
	if rw.writer == nil {
		t.Fatal("writer should not be nil")
	}

	records, err := readCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("expected 1 header row, got %d", len(records))
	}
	want := []string{"MIME Type", "Source Page", "Link Name", "Selector", "Link", "Status Code", "Error message", "Group"}
	for i, v := range want {
		if records[0][i] != v {
			t.Errorf("header[%d] = %q; want %q", i, records[0][i], v)
		}
	}
}

func TestWriteBrokenLink(t *testing.T) {
	path := t.TempDir() + "/test_output.csv"
	rw, err := newResultWriter(path)
	if err != nil {
		t.Fatal(err)
	}

	bl := BrokenLink{
		sourcePage: "https://example.com/page",
		mimeType:   "text/html",
		brokenURL:  "https://example.com/broken",
		statusCode: 404,
	}
	rw.writeBrokenLink(bl)
	rw.Close()

	records, err := readCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 rows (header + data), got %d", len(records))
	}
	want := []string{"text/html", "https://example.com/page", "", "", "https://example.com/broken", "404", ""}
	for i, v := range want {
		if records[1][i] != v {
			t.Errorf("row[%d] = %q; want %q", i, records[1][i], v)
		}
	}
}

func TestWriteBrokenLinkGroup(t *testing.T) {
	path := t.TempDir() + "/test_output.csv"
	rw, err := newResultWriter(path)
	if err != nil {
		t.Fatal(err)
	}

	rw.writeBrokenLink(BrokenLink{brokenURL: "https://example.com/a", statusCode: 404, group: "acme"})
	rw.writeBrokenLink(BrokenLink{brokenURL: "https://example.com/b", statusCode: 404, group: "=cmd|'/C calc'!A0"})
	rw.Close()

	records, err := readCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(records))
	}
	if got := records[1][7]; got != "acme" {
		t.Errorf("Group = %q; want %q", got, "acme")
	}
	if got := records[2][7]; got != "'=cmd|'/C calc'!A0" {
		t.Errorf("Group = %q; want formula-neutralised", got)
	}
}

func TestWriteBrokenLinkWithError(t *testing.T) {
	path := t.TempDir() + "/test_output.csv"
	rw, err := newResultWriter(path)
	if err != nil {
		t.Fatal(err)
	}

	bl := BrokenLink{
		sourcePage: "https://example.com/page",
		mimeType:   "image/png",
		brokenURL:  "https://example.com/img.png",
		statusCode: 0,
		errorMsg:   "connection refused",
	}
	rw.writeBrokenLink(bl)
	rw.Close()

	records, err := readCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 rows (header + data), got %d", len(records))
	}
	want := []string{"image/png", "https://example.com/page", "", "", "https://example.com/img.png", "0", "connection refused"}
	for i, v := range want {
		if records[1][i] != v {
			t.Errorf("row[%d] = %q; want %q", i, records[1][i], v)
		}
	}
}

func TestResultWriterCloseIsIdempotent(t *testing.T) {
	path := t.TempDir() + "/test_output.csv"
	rw, err := newResultWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := rw.Close(); err != nil {
		t.Fatalf("first Close() = %v; want nil", err)
	}
	if err := rw.Close(); err != nil {
		t.Fatalf("second Close() = %v; want nil", err)
	}
}

func TestResultWriterClose(t *testing.T) {
	path := t.TempDir() + "/test_output.csv"
	rw, err := newResultWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	rw.Close()

	if _, err := os.Stat(path); os.IsNotExist(err) {
		t.Fatal("file should exist after close")
	}

	records, err := readCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Errorf("expected 1 header row, got %d", len(records))
	}
}

func TestWriteBrokenLinkMultiple(t *testing.T) {
	path := t.TempDir() + "/test_output.csv"
	rw, err := newResultWriter(path)
	if err != nil {
		t.Fatal(err)
	}

	links := []BrokenLink{
		{sourcePage: "https://site1.com", mimeType: "text/html", brokenURL: "https://site1.com/a", statusCode: 404},
		{sourcePage: "https://site2.com", mimeType: "image/png", brokenURL: "https://site2.com/b.png", statusCode: 0, errorMsg: "connection reset"},
	}
	for _, bl := range links {
		rw.writeBrokenLink(bl)
	}
	rw.Close()

	records, err := readCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(records))
	}
	if records[1][5] != "404" {
		t.Errorf("first link status = %q; want %q", records[1][5], "404")
	}
	if records[2][6] != "connection reset" {
		t.Errorf("second link status = %q; want %q", records[2][6], "connection reset")
	}
}

func TestWriteBrokenLinkStripsNewlinesFromCells(t *testing.T) {
	path := t.TempDir() + "/test_output.csv"
	rw, err := newResultWriter(path)
	if err != nil {
		t.Fatal(err)
	}

	bl := BrokenLink{
		sourcePage: "https://example.com/page\n",
		mimeType:   "text/html",
		brokenURL:  "https://example.com/broken",
		linkName:   "UTPF (Union des Transports Publics et Ferroviaires)\r\n\nUTPF",
		statusCode: 404,
	}
	rw.writeBrokenLink(bl)
	rw.Close()

	records, err := readCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(records))
	}
	if got := records[1][2]; got != "UTPF (Union des Transports Publics et Ferroviaires)UTPF" {
		t.Errorf("LinkName = %q; want single line", got)
	}
	if got := records[1][1]; got != "https://example.com/page" {
		t.Errorf("SourcePage = %q; want newline stripped", got)
	}
}

func TestWriteBrokenLinkWithLinkName(t *testing.T) {
	path := t.TempDir() + "/test_output.csv"
	rw, err := newResultWriter(path)
	if err != nil {
		t.Fatal(err)
	}

	bl := BrokenLink{
		sourcePage: "https://example.com/page",
		mimeType:   "text/html",
		brokenURL:  "https://example.com/broken",
		linkName:   "Click Here",
		statusCode: 404,
	}
	rw.writeBrokenLink(bl)
	rw.Close()

	records, err := readCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(records))
	}
	if records[1][0] != "text/html" {
		t.Errorf("MIME Type = %q; want %q", records[1][0], "text/html")
	}
	if records[1][5] != "404" {
		t.Errorf("Status = %q; want %q", records[1][5], "404")
	}
	if records[1][2] != "Click Here" {
		t.Errorf("LinkName = %q; want %q", records[1][2], "Click Here")
	}
	if records[1][4] != "https://example.com/broken" {
		t.Errorf("BrokenLink = %q; want %q", records[1][4], "https://example.com/broken")
	}
}

func TestWriteBrokenLinkSpecialChars(t *testing.T) {
	path := t.TempDir() + "/test_output.csv"
	rw, err := newResultWriter(path)
	if err != nil {
		t.Fatal(err)
	}

	bl := BrokenLink{
		sourcePage: "https://example.com/page,1",
		mimeType:   "text/html",
		brokenURL:  "https://example.com/broken?q=a,b",
		statusCode: 0,
		errorMsg:   `timeout: "connection"`,
	}
	rw.writeBrokenLink(bl)
	rw.Close()

	records, err := readCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(records))
	}
	if !strings.Contains(records[1][1], "page") {
		t.Errorf("expected source page with comma to be quoted, got %q", records[1][1])
	}
	if !strings.Contains(records[1][4], "q=a,b") {
		t.Errorf("expected URL with comma to be quoted, got %q", records[1][4])
	}
}

func TestWriteBrokenLinkCSVFormulaInjection(t *testing.T) {
	path := t.TempDir() + "/test_output.csv"
	rw, err := newResultWriter(path)
	if err != nil {
		t.Fatal(err)
	}

	injected := []struct {
		payload string
		want    string
	}{
		{"=cmd|'/C calc'!A0", "'=cmd|'/C calc'!A0"},
		{"+SUM(A1:A9)", "'+SUM(A1:A9)"},
		{"@SUM(A1:A9)", "'@SUM(A1:A9)"},
		{"-2+3", "'-2+3"},
		{"\t=1+1", "' =1+1"},
		{" =1+1", "' =1+1"},
		{"  @SUM(A1)", "'  @SUM(A1)"},
		{"\u00a0=1+1", "'\u00a0=1+1"},
		{"\v+1", "'\v+1"},
	}
	for _, tt := range injected {
		bl := BrokenLink{
			sourcePage: tt.payload,
			linkName:   tt.payload,
			selector:   tt.payload,
			brokenURL:  tt.payload,
			statusCode: 0,
			errorMsg:   tt.payload,
		}
		rw.writeBrokenLink(bl)
	}
	rw.Close()

	records, err := readCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != len(injected)+1 {
		t.Fatalf("expected %d rows, got %d", len(injected)+1, len(records))
	}
	for i, tt := range injected {
		for col := 1; col <= 6; col++ {
			if col == 5 { // Status Code column is never user-controlled
				continue
			}
			got := records[i+1][col]
			if got != tt.want {
				t.Errorf("row %d col %d = %q; want formula-neutralised %q", i+1, col, got, tt.want)
			}
		}
	}
}

func TestSanitizeCSVCellSafeValuesUntouched(t *testing.T) {
	safe := []string{"", "text", "http://example.com?a=b", "not-stripped", "123"}
	for _, s := range safe {
		if got := sanitizeCSVCell(s); got != s {
			t.Errorf("sanitizeCSVCell(%q) = %q; want unchanged", s, got)
		}
	}
}

func TestWriteBrokenLinkAfterErrorIsIgnored(t *testing.T) {
	rw, err := newResultWriter(t.TempDir() + "/test.csv")
	if err != nil {
		t.Fatal(err)
	}

	// Once the writer has hit a storage error, further writes must be no-ops
	// rather than panicking or corrupting output.
	rw.mu.Lock()
	rw.err = errors.New("boom")
	rw.mu.Unlock()

	rw.writeBrokenLink(BrokenLink{brokenURL: "https://example.com/broken", statusCode: 404})

	if err := rw.Close(); err == nil {
		t.Error("Close() = nil; want the stored storage error")
	}
}

func TestErrAfterStorageFailure(t *testing.T) {
	rw, err := newResultWriter(t.TempDir() + "/test.csv")
	if err != nil {
		t.Fatal(err)
	}
	rw.mu.Lock()
	rw.err = errors.New("boom")
	rw.mu.Unlock()

	if err := rw.Err(); err == nil {
		t.Error("Err() = nil; want the stored storage error")
	}
	rw.Close()
}

func TestSanitizeCSVCellNormalizesWhitespace(t *testing.T) {
	tests := []struct{ in, want string }{
		{"foo\r\nbar", "foobar"},
		{"foo\rbar", "foobar"},
		{"foo\nbar", "foobar"},
		{"foo\tbar", "foo bar"},
		{"  \t\r\n", "   "}, // newlines removed, tab becomes a space, spaces kept
		{"\r\n", ""},
	}
	for _, tt := range tests {
		if got := sanitizeCSVCell(tt.in); got != tt.want {
			t.Errorf("sanitizeCSVCell(%q) = %q; want %q", tt.in, got, tt.want)
		}
	}
}

func readCSV(path string) ([][]string, error) {
	// #nosec G304 -- test helper reading back a CSV it just wrote.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		data = data[3:]
	}
	r := csv.NewReader(strings.NewReader(string(data)))
	r.Comma = csvSeparator
	return r.ReadAll()
}
