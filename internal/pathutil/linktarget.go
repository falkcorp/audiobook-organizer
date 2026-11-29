// file: internal/pathutil/linktarget.go
// version: 1.0.0
// guid: 2e9a3f6c-5b71-4d08-a4c2-9e1f7b3d6a50
// last-edited: 2026-11-29

package pathutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// ErrLinkTargetUnplaceable means a link's target has a ".." after something the
// kernel could not walk through: a component that does not exist, or one that
// is a regular file (or a link to one). The kernel refuses to open such a
// target, so it names nothing; a caller decides whether that is "points at
// nothing" or a refusal to judge.
var ErrLinkTargetUnplaceable = errors.New("link target has a '..' after something that is not a folder")

// ApplyLinkTarget returns where the text of a symbolic link names, applying
// each ".." the way the kernel does: after the folder before it has been
// followed. Joining and cleaning the text instead collapses "sub/../x" into
// "x" beside the link, when it is beside whatever "sub" points at.
//
// linkDir is the REAL folder the link sits in (already resolved); it is where a
// relative target starts. An absolute target starts at its volume root.
// resolve answers for one path: its real location, and whether it exists. It
// is how the caller's own filesystem access (bounds, caches, hung-mount
// handling) is kept; a doubt it returns (a permission error, say) is returned
// from here unchanged.
//
// The components up to the last ".." are resolved, so each folder a ".." follows
// is real. What comes after the last ".." is joined, not resolved: nothing
// depends on it, the last component may itself be a link, and the caller's loop
// follows it (and counts it). A component that does not exist is joined verbatim, and so is everything after it, except
// that a ".." there is ErrLinkTargetUnplaceable. A ".." is asked of resolve as
// "<folder>/..", which makes the kernel's own answer for the folder: a regular
// file gives "not a directory", which resolve reports as not existing.
//
// The result is for a verdict, never a path to open: see ResolveExistingPrefix.
func ApplyLinkTarget(linkDir, target string, resolve func(string) (real string, exists bool, err error)) (string, error) {
	var cur, rest string
	if filepath.IsAbs(target) {
		vol := filepath.VolumeName(target)
		cur, rest = vol+string(filepath.Separator), target[len(vol):]
	} else {
		cur, rest = linkDir, target
	}
	comps := splitComponents(rest)
	lastUp := -1
	for i, comp := range comps {
		if comp == ".." {
			lastUp = i
		}
	}
	// known: cur is a folder for certain (linkDir, the volume root, or the
	// result of a ".." step). A named component that resolved may be a file.
	known, gone := true, false
	for i, comp := range comps {
		switch comp {
		case ".":
			continue
		case "..":
			if gone {
				return "", fmt.Errorf("%q: %w", target, ErrLinkTargetUnplaceable)
			}
			if known {
				cur = filepath.Dir(cur) // a real folder's parent, no lookup needed
				continue
			}
			up, ok, err := resolve(cur + string(filepath.Separator) + "..")
			if err != nil {
				return "", err
			}
			if !ok {
				return "", fmt.Errorf("%q: %w", target, ErrLinkTargetUnplaceable)
			}
			cur, known = up, true
			continue
		}
		if i > lastUp || gone {
			// Nothing after the last ".." depends on what these resolve to: the
			// caller's own walk resolves the rest.
			cur = filepath.Join(cur, comp)
			known = false
			continue
		}
		next, ok, err := resolve(filepath.Join(cur, comp))
		if err != nil {
			return "", err
		}
		if !ok {
			gone, known = true, false
			cur = filepath.Join(cur, comp)
			continue
		}
		cur, known = next, false
	}
	return cur, nil
}

// splitComponents splits a path on its separator bytes only. A rune whose low
// byte is a separator (U+012F and U+4E2F are 0x2F truncated) is part of a name,
// so a rune is a separator only when it is ASCII: a split that truncated the
// rune to a byte would cut such a name in two and shift every ".." after it.
func splitComponents(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r < utf8.RuneSelf && os.IsPathSeparator(uint8(r)) })
}

// HasDotDot reports whether a link's target text has a ".." component.
func HasDotDot(target string) bool {
	for _, c := range splitComponents(target) {
		if c == ".." {
			return true
		}
	}
	return false
}
