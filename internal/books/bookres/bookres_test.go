// file: internal/books/bookres/bookres_test.go
// guid: bcb4d85b-f36d-45c1-8e16-064b16f1bf23

package bookres

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"testing"
)

// All lists every constant of type Resource in bookres.go once, in order. It is
// read from the source, so a constant added there and left out of All fails; a
// constant written without the type fails too.
func TestAll_IsEveryConstant(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "bookres.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var want []Resource
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, sp := range gd.Specs {
			vs := sp.(*ast.ValueSpec)
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "Resource" || len(vs.Values) != 1 {
				t.Fatalf("%v is not written as one Resource constant with a value", vs.Names)
			}
			lit, ok := vs.Values[0].(*ast.BasicLit)
			if !ok {
				t.Fatalf("%v is not a string literal", vs.Names)
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil || s == "" {
				t.Fatalf("%v = %s: %v", vs.Names, lit.Value, err)
			}
			want = append(want, Resource(s))
		}
	}
	if len(want) == 0 || !slices.Equal(All(), want) {
		t.Errorf("All() = %v\nconstants = %v", All(), want)
	}
	sorted := slices.Sorted(slices.Values(want))
	if len(slices.Compact(sorted)) != len(want) {
		t.Errorf("two constants share a value: %v", want)
	}
}

// The strings are stored with runs and named in the write sets of running
// kinds: a constant's value never changes. A new constant adds a row here.
func TestAll_StoredValues(t *testing.T) {
	want := []Resource{
		"books",
		"book_files",
		"authors",
		"series",
		"review_items",
		"embeddings",
		"operations",
		"catalog",
		"fingerprint_index",
		"settings",
		"activity",
		"files",
		"external_ids",
		"user_state",
		"metadata_cache",
		"field_states",
		"indexes",
		"ai_journal",
		"authority_lists",
		"sync_identity",
		"metrics",
		"cover_text",
		"file_provenance",
		"aux_stores",
		"ai_scans",
		"collections",
		"split_book_candidates",
		"asin_misses",
		"users",
		"auth_credentials",
		"auth_sessions",
		"library_scan",
		"scan_pending",
		"metafetch_backfill",
		"provider_answers",
	}
	if !slices.Equal(All(), want) {
		t.Errorf("All() = %q\nwant     %q", All(), want)
	}
}
