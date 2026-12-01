package main

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
)

func TestStatsPrintEmpty(t *testing.T) {
	st := NewStats()
	var buf bytes.Buffer
	st.Print(&buf)
	out := buf.String()

	for _, want := range []string{"CRAWL STATISTICS", "0 broken link found.", "Total visited:", "Total links:"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestStatsPrintCSVWithGroups(t *testing.T) {
	st := NewStats()
	st.RecordLink()
	st.For("acme").RecordLink()
	st.For("acme").RecordMime("text/html")
	st.For("acme").RecordError("text/html", ErrorCode(http.StatusNotFound))

	var buf bytes.Buffer
	st.PrintCSV(&buf)
	out := buf.String()

	for _, want := range []string{
		"Group;Section;Key;Count",
		";Links enqueued;;1",
		"acme;Links enqueued;;1",
		"acme;Visited resources;text/html;1",
		"acme;Errors by MIME type;text/html;1",
		"acme;Errors by status code;404;1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestStatsPrintWithErrors(t *testing.T) {
	st := NewStats()
	st.RecordMime("text/html")
	st.RecordMime("text/html")
	st.RecordLink()
	st.RecordLink()
	st.RecordError("text/html", ErrorCode(http.StatusNotFound))
	st.RecordError("image/png", ErrorCode(errCodeRequestFailed))

	var buf bytes.Buffer
	st.Print(&buf)
	out := buf.String()

	for _, want := range []string{
		"CRAWL STATISTICS",
		"text/html",
		"image/png",
		"404",
		"Not Found",
		"Total errors:",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "0 broken link found.") {
		t.Errorf("output claims zero broken links despite recorded errors:\n%s", out)
	}
}
