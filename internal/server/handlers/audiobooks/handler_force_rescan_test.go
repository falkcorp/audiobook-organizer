// file: internal/server/handlers/audiobooks/handler_force_rescan_test.go
// version: 1.2.0
// guid: 8e2b4a17-6c3d-4f9a-b105-7d2e4f8c6a03
// last-edited: 2026-12-03

// Tests for ForceRescanAudiobook, the only per-book forced re-read that is
// precise.
//
// Why this handler exists at all: the alternative is triggering library.scan
// with folder_path + force_update, which nils the scan cache for everything in
// scope. Folders are not uniformly small -- measured 2026-08-24,
// /mnt/bigdata/books/newbooks/audiobooks holds 1,458 files directly -- so that
// route re-reads 1,458 files to rescan one book. Setting NeedsRescan re-reads
// exactly one.

package audiobookshandler_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestForceRescanAudiobook_FlagsTheBook(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil)
	d.store.EXPECT().MarkNeedsRescan("b1").Return(nil)

	c, w := newCtx("POST", "/audiobooks/b1/force-rescan", nil, p("id", "b1"))
	h.ForceRescanAudiobook(c)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (body %s)", w.Code, w.Body.String())
	}
	// The mock is strict: if MarkNeedsRescan were never called the expectation
	// would fail. Assert the response too, because a handler that returns 200
	// without flagging anything is the failure mode that matters -- the caller
	// believes the book will be re-read and it never will be.
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	body, _ := resp["data"].(map[string]any)
	if body == nil {
		body = resp
	}
	if body["needs_rescan"] != true {
		t.Errorf("response must confirm the flag was set, got %v", body["needs_rescan"])
	}
}

// The load-bearing guard. A swallowed MarkNeedsRescan error is indistinguishable
// from success at the call site: the caller is told the book is queued and it
// simply never gets re-read. Mutation-tested by replacing the error branch with
// a fallthrough to RespondWithOK -- this test then fails, the happy-path test
// does not.
func TestForceRescanAudiobook_StoreErrorIsNotSwallowed(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil)
	d.store.EXPECT().MarkNeedsRescan("b1").Return(errString("pebble write failed"))

	c, w := newCtx("POST", "/audiobooks/b1/force-rescan", nil, p("id", "b1"))
	h.ForceRescanAudiobook(c)

	if w.Code == http.StatusOK {
		t.Fatal("a failed MarkNeedsRescan returned 200: the caller is told the " +
			"book is queued for a rescan that will never happen")
	}
	if w.Code != http.StatusInternalServerError {
		t.Errorf("want 500, got %d", w.Code)
	}
}

// A missing book must not be flagged -- MarkNeedsRescan has no expectation here,
// so the strict mock fails the test if the handler calls it anyway.
func TestForceRescanAudiobook_NotFoundDoesNotFlag(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookByID("nope").Return(nil, nil)

	c, w := newCtx("POST", "/audiobooks/nope/force-rescan", nil, p("id", "nope"))
	h.ForceRescanAudiobook(c)

	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", w.Code)
	}
}

// The scan's dirty-folder scope drops a folder outside every import path, the
// library root and the iTunes root, so a flag on a book there is never acted
// on. The handler must say so instead of answering 200: MarkNeedsRescan has no
// expectation, so the strict mock fails the test if it is called anyway.
func TestForceRescanAudiobook_OutsideScanScopeIsRefusedAndNotFlagged(t *testing.T) {
	h, d := newHandler(t)
	var asked string
	h.SetDirtyFolderScope(func(dir string) (bool, error) { asked = dir; return false, nil })
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", FilePath: "/downloads/incomplete/Hush/hush.m4b"}, nil)
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{{ID: "f1", BookID: "b1", FilePath: "/downloads/incomplete/Hush/hush.m4b"}}, nil)

	c, w := newCtx("POST", "/audiobooks/b1/force-rescan", nil, p("id", "b1"))
	h.ForceRescanAudiobook(c)

	if w.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d (body %s)", w.Code, w.Body.String())
	}
	assert.Contains(t, w.Body.String(), "OUTSIDE_SCAN_SCOPE")
	assert.Contains(t, w.Body.String(), "import path", "the refusal names the remedy")
	assert.Contains(t, w.Body.String(), "force_update", "a folder scan without force_update would skip the unchanged book, so the remedy must name it")
	assert.Equal(t, "/downloads/incomplete/Hush", asked, "the folder checked is the one GetDirtyBookFolders derives: the book path's parent")
}

func TestForceRescanAudiobook_InScopeIsFlagged(t *testing.T) {
	h, d := newHandler(t)
	h.SetDirtyFolderScope(func(string) (bool, error) { return true, nil })
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", FilePath: "/library/Gotham/Hush/hush.m4b"}, nil)
	d.store.EXPECT().MarkNeedsRescan("b1").Return(nil)

	c, w := newCtx("POST", "/audiobooks/b1/force-rescan", nil, p("id", "b1"))
	h.ForceRescanAudiobook(c)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (body %s)", w.Code, w.Body.String())
	}
}

// A scope check that could not answer is not "out of scope": telling the user
// their book is outside every root would be a guess. 500, nothing flagged.
func TestForceRescanAudiobook_ScopeCheckErrorIsA500AndNotFlagged(t *testing.T) {
	h, d := newHandler(t)
	h.SetDirtyFolderScope(func(string) (bool, error) { return false, errors.New("read import paths: db unavailable") })
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", FilePath: "/library/Gotham/Hush/hush.m4b"}, nil)

	c, w := newCtx("POST", "/audiobooks/b1/force-rescan", nil, p("id", "b1"))
	h.ForceRescanAudiobook(c)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d (body %s)", w.Code, w.Body.String())
	}
}

// A handler wired without the scope check must not silently flag: the flag
// would be unverifiable, which is the failure this guard exists for.
func TestForceRescanAudiobook_UnwiredScopeCheckIsA500AndNotFlagged(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", FilePath: "/library/Gotham/Hush/hush.m4b"}, nil)

	c, w := newCtx("POST", "/audiobooks/b1/force-rescan", nil, p("id", "b1"))
	h.ForceRescanAudiobook(c)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d (body %s)", w.Code, w.Body.String())
	}
}

// With the real scan service behind the check, the handler and the scan agree:
// a book under an enabled import path is flagged, a book in a download folder
// is refused, and a book under a DISABLED import path is refused too.
func TestForceRescanAudiobook_UsesTheScansOwnScope(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	enabled := filepath.Join(base, "Gotham Imports")
	disabled := filepath.Join(base, "Arkham Imports")
	downloads := filepath.Join(base, "Joker Downloads", "incomplete")
	for _, dir := range []string{enabled, disabled, downloads} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	ss := scanner.NewScanService(&database.MockStore{
		GetAllImportPathsFunc: func() ([]database.ImportPath, error) {
			return []database.ImportPath{{ID: 1, Path: enabled, Enabled: true}, {ID: 2, Path: disabled, Enabled: false}}, nil
		},
	})

	for _, tc := range []struct {
		name     string
		dir      string
		wantCode int
	}{
		{"enabled import path", enabled, http.StatusOK},
		{"download folder", downloads, http.StatusConflict},
		{"disabled import path", disabled, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, d := newHandler(t)
			h.SetDirtyFolderScope(ss.DirtyFolderInScope)
			d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", FilePath: filepath.Join(tc.dir, "Hush", "hush.m4b")}, nil)
			if tc.wantCode == http.StatusOK {
				d.store.EXPECT().MarkNeedsRescan("b1").Return(nil)
			} else {
				d.store.EXPECT().GetBookFiles("b1").Return(nil, nil)
			}
			c, w := newCtx("POST", "/audiobooks/b1/force-rescan", nil, p("id", "b1"))
			h.ForceRescanAudiobook(c)
			if w.Code != tc.wantCode {
				t.Fatalf("want %d, got %d (body %s)", tc.wantCode, w.Code, strings.TrimSpace(w.Body.String()))
			}
		})
	}
}

// book.file_path is stale for a moved or re-pointed book. GetDirtyBookFolders
// lists the folders of the book_file rows too, so a book whose recorded path is
// out of scope but one of whose files is in scope is flagged, not refused.
func TestForceRescanAudiobook_StaleFilePathWithInScopeBookFileIsFlagged(t *testing.T) {
	h, d := newHandler(t)
	var asked []string
	h.SetDirtyFolderScope(func(dir string) (bool, error) {
		asked = append(asked, dir)
		return strings.HasPrefix(dir, "/library/"), nil
	})
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", FilePath: "/stale/Gotham/hush.m4b"}, nil)
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{
		{ID: "f1", BookID: "b1", FilePath: "/elsewhere/Hush/part1.m4b"},
		{ID: "f2", BookID: "b1", FilePath: ""},
		{ID: "f3", BookID: "b1", FilePath: "/library/Gotham/Hush/part2.m4b"},
	}, nil)
	d.store.EXPECT().MarkNeedsRescan("b1").Return(nil)

	c, w := newCtx("POST", "/audiobooks/b1/force-rescan", nil, p("id", "b1"))
	h.ForceRescanAudiobook(c)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (body %s)", w.Code, w.Body.String())
	}
	assert.Equal(t, []string{"/stale/Gotham", "/elsewhere/Hush", "/library/Gotham/Hush"}, asked,
		"the recorded path is tried first, then each file row's folder (an empty path is skipped), stopping at the first in scope")
}

func TestForceRescanAudiobook_NoFolderInScopeAmongSeveralIsRefused(t *testing.T) {
	h, d := newHandler(t)
	h.SetDirtyFolderScope(func(string) (bool, error) { return false, nil })
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", FilePath: "/stale/Gotham/hush.m4b"}, nil)
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{
		{ID: "f1", BookID: "b1", FilePath: "/elsewhere/Hush/part1.m4b"},
		{ID: "f2", BookID: "b1", FilePath: "/downloads/Hush/part2.m4b"},
	}, nil)

	c, w := newCtx("POST", "/audiobooks/b1/force-rescan", nil, p("id", "b1"))
	h.ForceRescanAudiobook(c)

	if w.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d (body %s)", w.Code, w.Body.String())
	}
}

// A recorded path that is already in scope needs no file read: the strict mock
// has no GetBookFiles expectation, so reading them fails the test.
func TestForceRescanAudiobook_InScopeRecordedPathReadsNoFileRows(t *testing.T) {
	h, d := newHandler(t)
	h.SetDirtyFolderScope(func(string) (bool, error) { return true, nil })
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", FilePath: "/library/Gotham/Hush/hush.m4b"}, nil)
	d.store.EXPECT().MarkNeedsRescan("b1").Return(nil)

	c, w := newCtx("POST", "/audiobooks/b1/force-rescan", nil, p("id", "b1"))
	h.ForceRescanAudiobook(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (body %s)", w.Code, w.Body.String())
	}
}

// Neither a failed file read nor a failed scope check on a file's folder may be
// reported as "out of scope" or as success: 500, nothing flagged.
func TestForceRescanAudiobook_FileReadOrScopeErrorOnAFileIsA500(t *testing.T) {
	t.Run("file read fails", func(t *testing.T) {
		h, d := newHandler(t)
		h.SetDirtyFolderScope(func(string) (bool, error) { return false, nil })
		d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", FilePath: "/stale/hush.m4b"}, nil)
		d.store.EXPECT().GetBookFiles("b1").Return(nil, errors.New("pebble read failed"))

		c, w := newCtx("POST", "/audiobooks/b1/force-rescan", nil, p("id", "b1"))
		h.ForceRescanAudiobook(c)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("want 500, got %d (body %s)", w.Code, w.Body.String())
		}
	})
	t.Run("scope check on a file folder fails", func(t *testing.T) {
		h, d := newHandler(t)
		h.SetDirtyFolderScope(func(dir string) (bool, error) {
			if strings.HasPrefix(dir, "/library") {
				return false, errors.New("read import paths: db unavailable")
			}
			return false, nil
		})
		d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", FilePath: "/stale/hush.m4b"}, nil)
		d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{{ID: "f1", BookID: "b1", FilePath: "/library/Hush/h.m4b"}}, nil)

		c, w := newCtx("POST", "/audiobooks/b1/force-rescan", nil, p("id", "b1"))
		h.ForceRescanAudiobook(c)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("want 500, got %d (body %s)", w.Code, w.Body.String())
		}
	})
}
