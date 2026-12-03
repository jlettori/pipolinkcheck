package main

import (
	"net/url"
	"strings"
)

// samePageURL compares destinations without fragments, which are not sent in HTTP requests.
func samePageURL(a, b string) bool {
	u, err := url.Parse(a)
	if err != nil {
		return false
	}
	v, err := url.Parse(b)
	if err != nil {
		return false
	}
	path := func(u *url.URL) string {
		if u.EscapedPath() == "" {
			return "/"
		}
		return u.EscapedPath()
	}
	return strings.EqualFold(u.Scheme, v.Scheme) && strings.EqualFold(u.Host, v.Host) &&
		path(u) == path(v) && u.RawQuery == v.RawQuery && u.ForceQuery == v.ForceQuery
}

// urlMatchesPrefix reports whether u is within the scope of the prefix URL.
// Matching is done on scheme, exact host, and path elements so that a
// look-alike host such as "example.com.evil.com" is never treated
// as "example.com".
func urlMatchesPrefix(u *url.URL, prefix *url.URL) bool {
	// Scheme is lowercased by url.Parse; host is case-insensitive but preserved
	// as typed, so it needs a case-insensitive comparison.
	if u.Scheme != prefix.Scheme {
		return false
	}

	if !strings.EqualFold(u.Host, prefix.Host) {
		return false
	}

	return pathHasPrefix(u.Path, prefix.Path)
}

// pathHasPrefix reports whether path begins with prefix, matching only on
// path-element boundaries so "/guide/2" matches "/guide" but
// "/guidet" does not.
func pathHasPrefix(path, prefix string) bool {
	if prefix == "" {
		return true
	}

	if !strings.HasPrefix(path, prefix) {
		return false
	}

	if strings.HasSuffix(prefix, "/") {
		return true
	}

	return len(path) == len(prefix) || strings.HasPrefix(path[len(prefix):], "/")
}
