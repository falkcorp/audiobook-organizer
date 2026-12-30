// file: core/archtest/prefilter.go
// guid: 620d2f01-7a26-4eac-9c7d-32f26a01c6a6

package archtest

import (
	"bytes"
	"go/parser"
	"go/token"
	"os"
	"strconv"
)

// lacksImport reports whether one Go source certainly does not import path and
// holds no //go:linkname line, so a guard over that package's symbols need not
// parse its bodies. src is as for parser.ParseFile, and any doubt (unreadable or
// unparsable imports) is false: the guard's own parse then reports it.
func lacksImport(file string, src any, path string) bool {
	b, ok := sourceBytes(file, src)
	if !ok || bytes.Contains(b, []byte("go:linkname")) {
		return false
	}
	f, err := parser.ParseFile(token.NewFileSet(), file, b, parser.ImportsOnly)
	if err != nil {
		return false
	}
	for _, imp := range f.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err != nil || p == path {
			return false
		}
	}
	return true
}

// spellsNone reports whether one Go source holds none of names, which no
// identifier in it can then be.
func spellsNone(file string, src any, names ...string) bool {
	b, ok := sourceBytes(file, src)
	if !ok {
		return false
	}
	for _, n := range names {
		if bytes.Contains(b, []byte(n)) {
			return false
		}
	}
	return true
}

func sourceBytes(file string, src any) ([]byte, bool) {
	switch s := src.(type) {
	case nil:
		b, err := os.ReadFile(file)
		return b, err == nil
	case []byte:
		return s, true
	case string:
		return []byte(s), true
	}
	return nil, false
}
