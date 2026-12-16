// file: internal/books/ui_redirects.go
// guid: 3c31387c-4243-4f52-9c8f-0ba799143a43

package books

import (
	"net/url"
	"strings"
)

// Former page addresses (before the F9-03 shell flip) and where they live now.
// The platform spec says a former bookmark lands on NotFound (D13); the owner
// asked for these redirects instead (2026-12-16), so links in mail, notes and
// bookmarks keep working. They run in the UI handler's page middleware, so
// only a page load that no server route claimed reaches them, and each target
// is a fixed same-origin path built here: nothing from the request but the
// path tail and the query is carried over.

// booksPageSegments are the audiobook pages that moved under /books/ with
// their whole subtree (/library/42 -> /books/library/42).
var booksPageSegments = map[string]bool{
	"library": true, "fingerprints": true, "works": true, "files": true, "series": true,
	"authors": true, "playlists": true, "collections": true, "versions": true, "review": true,
}

// movedPages are former pages that kept their meaning under another name.
var movedPages = map[string]string{
	"operations":  "/activity",
	"diagnostics": "/system",
}

// settingsPanels are the books settings panels, the former Settings page's
// ?tab=<id> values (web/src/modules/books/module.tsx settingsPanels).
var settingsPanels = map[string]bool{
	"library": true, "itunes": true, "metadata": true, "dedup": true, "paths": true,
	"performance": true, "security": true, "api-keys": true, "notifications": true,
	"tools": true, "system": true, "temp-login": true,
}

// Former dedup addresses: the old DedupRedirect's table, now server-side.
var (
	dedupTabTargets = map[string]string{
		"books":           "lane=dupes&layer=exact",
		"book-duplicates": "lane=dupes&layer=exact",
		"embedding":       "lane=dupes",
		"acoustic":        "lane=dupes&layer=acoustid",
		"authors":         "lane=authors",
		"series":          "lane=authors&view=series",
		"ai":              "lane=authors&view=ai",
		"reconcile":       "lane=repairs&fixer=reconcile.missing-files",
		"split-books":     "lane=repairs&fixer=fragment-consolidation",
	}
	dedupPaths = map[string]bool{"/dedup": true, "/dedup/labels": true, "/authors/dedup": true, "/books/dedup": true}
)

const reviewPath = "/books/review"

// formerPageTarget returns where a former page address now lives, with its
// query kept; ok is false for any other path. The first segment is matched
// without regard to case, as the old client router did, and a trailing slash
// is ignored.
func formerPageTarget(p, rawQuery string) (string, bool) {
	clean := strings.TrimRight(p, "/")
	if clean == "" || strings.Contains(clean, "//") {
		return "", false
	}
	lower := strings.ToLower(clean)
	if dedupPaths[lower] {
		return dedupTarget(lower, rawQuery), true
	}
	first, rest, _ := strings.Cut(strings.TrimPrefix(clean, "/"), "/")
	first = strings.ToLower(first)
	tail := ""
	if rest != "" {
		tail = "/" + rest
	}
	switch {
	case booksPageSegments[first]:
		return withQuery("/books/"+first+tail, rawQuery), true
	case movedPages[first] != "" && rest == "":
		return withQuery(movedPages[first], rawQuery), true
	case first == "m":
		return withQuery("/books/m"+tail, rawQuery), true
	case first == "settings" && rest == "":
		q, err := url.ParseQuery(rawQuery)
		if err != nil {
			return "", false
		}
		if tab := q.Get("tab"); settingsPanels[tab] {
			return "/settings/books." + tab, true
		}
	}
	return "", false
}

func withQuery(p, rawQuery string) string {
	if rawQuery == "" {
		return p
	}
	return p + "?" + rawQuery
}

// dedupTarget is the old DedupRedirect: the lane for the former tab, with only
// book and band kept from the query.
func dedupTarget(lower, rawQuery string) string {
	q, _ := url.ParseQuery(rawQuery)
	var base string
	switch tab, has := q.Get("tab"), q.Has("tab"); {
	case lower == "/dedup/labels":
		base = "lane=dupes&view=labels"
	case !has || tab == "":
		base = "lane=dupes&layer=exact"
	case dedupTabTargets[tab] != "":
		base = dedupTabTargets[tab]
	default:
		base = "lane=dupes"
	}
	// The lane's own pairs first, then book and band, in the old redirect's
	// order (url.Values.Encode would sort them).
	out := base
	for _, k := range []string{"book", "band"} {
		if v := q.Get(k); v != "" {
			out += "&" + k + "=" + url.QueryEscape(v)
		}
	}
	return reviewPath + "?" + out
}
