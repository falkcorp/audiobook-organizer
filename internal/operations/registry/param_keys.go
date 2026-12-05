// file: internal/operations/registry/param_keys.go
// version: 1.0.0
// guid: 6c0e8d41-2f73-4a95-b8d6-91e5a3c7f204
// last-edited: 2026-12-04

package registry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
)

// maxKeyCheckDepth bounds the walk of CheckKeyCollisions. encoding/json accepts
// nesting to 10000; params that deep are not params, and the walk is recursive.
const maxKeyCheckDepth = 256

// KeyCollisionError is params with two object keys that encoding/json cannot
// tell apart: equal under strings.EqualFold, identical spellings included. It is
// the caller's to fix (an HTTP 400).
type KeyCollisionError struct {
	// Path is where the object sits ("$" for the top level, "$.a[2].b" below).
	Path string
	// A and B are the two keys, in the order the body gave them.
	A, B string
}

func (e *KeyCollisionError) Error() string {
	if e.A == e.B {
		return fmt.Sprintf("params key %q at %s appears twice; send it once", e.A, e.Path)
	}
	return fmt.Sprintf("params keys %q and %q at %s differ only in case; send one of them", e.A, e.B, e.Path)
}

// CheckKeyCollisions refuses params that hold, in any object at any depth, two
// keys that are strings.EqualFold-equal.
//
// encoding/json matches an object key to a struct field case-insensitively and
// lets the last matching key win, so such an object means different things to
// different readers: a reader that decodes the bytes as sent sees the later key,
// while one that first re-serializes the object through a map (a map sorts its
// keys, uppercase before lowercase) sees whichever the sort left last. A start
// route's permission check and the run's own decode are two such readers, so
// params that disagree between them cannot be allowed to reach either. Refusing
// them at every route that takes params from a caller, and treating them as
// asking for the move wherever stored params are judged
// (opaccess.FileMoveStartPermissions), closes the whole class instead of the
// one key a probe used.
//
// Absent params, JSON null and bytes that are not valid JSON have no such
// collision and return nil; whether they are acceptable is the caller's own
// check.
func CheckKeyCollisions(params []byte) error {
	t := bytes.TrimSpace(params)
	if len(t) == 0 || !json.Valid(t) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(t))
	return walkKeyCollisions(dec, "$", 0)
}

// walkKeyCollisions consumes one JSON value from dec.
func walkKeyCollisions(dec *json.Decoder, path string, depth int) error {
	tok, err := dec.Token()
	if err != nil {
		return nil // json.Valid vouched for the bytes; nothing to refuse
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	if depth >= maxKeyCheckDepth {
		return &KeyCollisionError{Path: path, A: "(nesting too deep)", B: "(nesting too deep)"}
	}
	switch d {
	case '{':
		seen := map[string]string{}
		for dec.More() {
			kt, kerr := dec.Token()
			if kerr != nil {
				return nil
			}
			key, _ := kt.(string)
			folded := foldKey(key)
			if prev, dup := seen[folded]; dup {
				return &KeyCollisionError{Path: path, A: prev, B: key}
			}
			seen[folded] = key
			if err := walkKeyCollisions(dec, path+"."+key, depth+1); err != nil {
				return err
			}
		}
		_, _ = dec.Token() // the closing brace
	case '[':
		for i := 0; dec.More(); i++ {
			if err := walkKeyCollisions(dec, fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
				return err
			}
		}
		_, _ = dec.Token() // the closing bracket
	}
	return nil
}

// foldKey maps s to a string that is equal for exactly the keys
// strings.EqualFold treats as equal: each rune becomes the smallest member of
// its simple-folding orbit. (strings.ToLower is not that: the Kelvin sign folds
// to "k" and the long s to "s", and encoding/json matches them.)
func foldKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		low := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < low {
				low = f
			}
		}
		b.WriteRune(low)
	}
	return b.String()
}
