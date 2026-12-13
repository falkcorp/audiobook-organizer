// file: tools/cmd/reconcile-book-counts/main_test.go
// guid: 5206d5d4-879c-46e1-9351-8ebd37fbbe4a

package main

import (
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex/searchindextest"
	"github.com/falkcorp/audiobook-organizer/internal/search"
)

// treeHash hashes every path, mode and file body under dir, so a test can
// tell that a read-only open wrote nothing.
func treeHash(t *testing.T, dir string) [32]byte {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		_, _ = io.WriteString(h, rel+"\x00")
		if d.IsDir() {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		_, err = io.Copy(h, f)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// TestIndexDocCount_NativeBooksIndexReadOnly (F7-09 ruling R25): the tool
// reads core's native books index (<db parent>/index/books/books.bleve), built
// here by core's real engine with books' own spec, and counts its documents
// without writing a byte to it.
func TestIndexDocCount_NativeBooksIndexReadOnly(t *testing.T) {
	d := searchindextest.OpenDocs(t, []search.BookDocument{
		{BookID: "b1", Title: "The Long Halloween"},
		{BookID: "b2", Title: "Year One"},
		{BookID: "b3", Title: "The Killing Joke"},
	})
	path := d.Engine.Path(searchindex.Module, searchindex.Name)
	if got, want := filepath.Base(path), "books.bleve"; got != want {
		t.Fatalf("native index file %q, want %q", got, want)
	}
	if err := d.Engine.Close(); err != nil {
		t.Fatal(err)
	}
	before := treeHash(t, path)
	n, err := indexDocCount(path)
	if err != nil {
		t.Fatalf("indexDocCount: %v", err)
	}
	if n != 3 {
		t.Errorf("DocCount = %d, want 3", n)
	}
	if treeHash(t, path) != before {
		t.Error("the read-only open changed the index directory")
	}
}

// TestIndexDocCount_RefusesLibraryBleve: HEAD's index is refused by name,
// before anything opens it (F7-09 ruling R25).
func TestIndexDocCount_RefusesLibraryBleve(t *testing.T) {
	path := filepath.Join(t.TempDir(), "library.bleve")
	if _, err := indexDocCount(path + string(filepath.Separator)); !errors.Is(err, errLegacyIndex) {
		t.Fatalf("indexDocCount(library.bleve) = %v, want errLegacyIndex", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused path exists afterwards (stat: %v)", err)
	}
}

// TestIndexDocCount_MissingIndexIsNotCreated: a read-only open of a path that
// holds no index fails and creates nothing.
func TestIndexDocCount_MissingIndexIsNotCreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "books.bleve")
	if _, err := indexDocCount(path); err == nil {
		t.Fatal("indexDocCount of a missing index succeeded")
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing index was created (stat: %v)", err)
	}
}
