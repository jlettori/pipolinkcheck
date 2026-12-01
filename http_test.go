package main

import (
	"net/url"
	"testing"
)

func TestPathHasPrefixBoundaries(t *testing.T) {
	tests := []struct {
		path, prefix string
		want         bool
	}{
		{"/guide/", "/guide/", true},
		{"/guide/page", "/guide/", true},
		{"/guide/page", "/guide", true},
		{"/guide", "/guide", true},
		{"/guidet", "/guide", false},
		{"/guide2/", "/guide", false},
		{"/anything", "", true},
	}
	for _, tt := range tests {
		if got := pathHasPrefix(tt.path, tt.prefix); got != tt.want {
			t.Errorf("pathHasPrefix(%q, %q) = %v; want %v", tt.path, tt.prefix, got, tt.want)
		}
	}
}

func TestURLMatchesPrefixLookAlikeHosts(t *testing.T) {
	tests := []struct {
		url, prefix string
		want        bool
	}{
		{"https://example.com/guide/", "https://example.com/guide/", true},
		{"https://example.com.evil.com/guide/", "https://example.com/guide/", false},
		{"HTTPS://EXAMPLE.COM/guide/", "https://example.com/guide/", true},
		{"https://example.com:443/guide/", "https://example.com/guide/", false},
		{"https://example.com", "https://example.com", true},
	}
	for _, tt := range tests {
		u, err := url.Parse(tt.url)
		if err != nil {
			t.Fatal(err)
		}
		p, err := url.Parse(tt.prefix)
		if err != nil {
			t.Fatal(err)
		}
		if got := urlMatchesPrefix(u, p); got != tt.want {
			t.Errorf("urlMatchesPrefix(%q, %q) = %v; want %v", tt.url, tt.prefix, got, tt.want)
		}
	}
}
