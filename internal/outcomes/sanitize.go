// file: internal/outcomes/sanitize.go
// version: 1.0.0
// guid: 6a2f8d14-b093-4c7e-85d1-3e9c0f7a5b68
// last-edited: 2026-11-29

package outcomes

import (
	"regexp"
	"strings"
	"unicode"
)

// Entry.Detail is built from error text, and error text carries what the
// server knows about itself: absolute paths (the library root, a user's home),
// hostnames and addresses, and the body a provider returned. The ledger is
// served over the API, so every Detail is scrubbed once, at record time, in
// Ledger.Record: no emit point can forget to, and nothing unscrubbed is ever
// stored. SanitizeDetail is exported so a caller can scrub a string it builds
// for another sink the same way.
//
// What is kept: the reason words and a file's base name, which is what a
// reviewer needs ("Batcave.m4b: disk full"). What is removed: directories,
// hosts, ports, URLs (reduced to <url>), control characters.

var (
	urlRE = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s"'<>]*`)
	// host:port and bare IPv4/IPv6 literals ("dial tcp 192.0.2.7:443").
	hostPortRE = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?\b|\[[0-9a-fA-F:]+\](?::\d+)?|\b[a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)+:\d{2,5}\b`)
	// An absolute path: unix, a drive letter, a UNC share, or a root marker
	// left by the literal root pass. Not preceded by a word character or dot,
	// so "and/or" and "v1.2/x" are not paths.
	pathRE = regexp.MustCompile(`(^|[^\w.])((?:[A-Za-z]:[\\/]|\\\\|/|\x01)[^\s"'<>|]*)`)
)

// A path under a configured root: directory segments may contain spaces (the
// library is organised as "Author Name/Title"), the final element may not.
var rootPathRE = regexp.MustCompile(`\x01(?:[^/\\"'<>|:]*[/\\])*[^\s"'<>|:]*`)

const rootMark = "\x01"

// SanitizeDetail returns s with paths reduced to base names, the given
// configured roots replaced by <library>, URLs and host addresses replaced by
// <url> and <host>, control characters removed and the result clipped to
// MaxDetailLen.
func SanitizeDetail(s string, roots ...string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	for _, root := range roots {
		root = strings.TrimRight(root, `/\`)
		if len(root) < 2 {
			continue
		}
		s = strings.ReplaceAll(s, root, rootMark)
	}
	s = rootPathRE.ReplaceAllStringFunc(s, func(m string) string {
		i := strings.LastIndexAny(m, `/\`)
		base := strings.TrimRight(m[i+1:], ".,;)]}")
		if i < 0 || base == "" || base == rootMark {
			return "<library>"
		}
		return base + m[i+1+len(base):] // the base, then any trailing punctuation
	})
	s = urlRE.ReplaceAllString(s, "<url>")
	s = hostPortRE.ReplaceAllString(s, "<host>")
	s = pathRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := pathRE.FindStringSubmatch(m)
		lead, tok := sub[1], sub[2]
		// Trailing sentence punctuation is not part of the path.
		trimmed := strings.TrimRight(tok, ".,;:)]}")
		tail := tok[len(trimmed):]
		i := strings.LastIndexAny(trimmed, `/\`)
		base := trimmed[i+1:]
		if strings.HasPrefix(trimmed, rootMark) && (base == "" || base == rootMark) {
			return lead + "<library>" + tail
		}
		base = strings.TrimPrefix(base, rootMark)
		if base == "" {
			return lead + "<path>" + tail
		}
		return lead + base + tail
	})
	s = strings.ReplaceAll(s, rootMark, "<library>")
	return clip(s)
}
