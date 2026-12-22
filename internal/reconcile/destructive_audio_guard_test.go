// file: internal/reconcile/destructive_audio_guard_test.go
// guid: 8f05609b-fd03-4029-9f2d-e1f6af1867b3

package reconcile

import (
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

// The cleanup deletes the duplicate's row for good and its file from disk. Being
// in one version group does not make two files the same audio: another edition, or
// a book grouped by mistake, is kept unless the kept copy's file is the same file
// byte for byte.
func TestCleanupDuplicateVersionGroups_DifferentAudioIsNeverDeleted(t *testing.T) {
	for name, keep := range map[string]string{"different content": "other", "different length": "other audio"} {
		for _, dry := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				f := newCleanupFixture(t)
				if err := os.WriteFile(filepath.Join(f.root, "a.m4b"), []byte(keep), 0o644); err != nil {
					t.Fatal(err)
				}
				res, err := CleanupDuplicateVersionGroups(f.store, f.root, dry)
				if err != nil {
					t.Fatal(err)
				}
				if res.DuplicatesRemoved != 0 || res.FilesDeleted != 0 {
					t.Errorf("dry=%v: %+v, want nothing removed", dry, res)
				}
				f.requireFile(true)
				f.requireBookGone("02", false)
			})
		}
	}
	t.Run("kept copy has no file", func(t *testing.T) {
		f := newCleanupFixture(t)
		if err := os.RemoveAll(filepath.Join(f.root, "a.m4b")); err != nil {
			t.Fatal(err)
		}
		if _, err := CleanupDuplicateVersionGroups(f.store, f.root, false); err != nil {
			t.Fatal(err)
		}
		f.requireFile(true)
		f.requireBookGone("02", false)
	})
}

// novgFixture is a real store with one primary in a version group and one
// ungrouped library book, both titled "Same".
func novgFixture(t *testing.T, primaryAuthor, dupAuthor string, grouped bool) (s *database.PebbleStore, root string) {
	t.Helper()
	s, err := database.NewPebbleStore(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.WaitForWarmup()
	root = t.TempDir()
	add := func(id, author, vg string) {
		p := filepath.Join(root, id+".m4b")
		if err := os.WriteFile(p, []byte("audio of "+id), 0o644); err != nil {
			t.Fatal(err)
		}
		b := &database.Book{ID: id, Title: "Same", FilePath: p}
		if author != "" {
			a, err := s.GetAuthorByName(author)
			if err != nil || a == nil {
				if a, err = s.CreateAuthor(author); err != nil {
					t.Fatal(err)
				}
			}
			b.AuthorID = &a.ID
		}
		if vg != "" {
			b.VersionGroupID, b.IsPrimaryVersion = &vg, new(true)
		}
		if _, err := s.CreateBook(b); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateBookFile(&database.BookFile{BookID: id, FilePath: p, FileHash: "hash-" + id}); err != nil {
			t.Fatal(err)
		}
	}
	vg := ""
	if grouped {
		vg = "vg-1"
	}
	add("P", primaryAuthor, vg)
	add("D", dupAuthor, "")
	return s, root
}

func bothLive(t *testing.T, s *database.PebbleStore) {
	t.Helper()
	for _, id := range []string{"P", "D"} {
		if b, err := s.GetBookByID(id); err != nil || b == nil || b.IsSoftDeleted() {
			t.Errorf("book %s was trashed (err %v)", id, err)
		}
	}
}

// "Same" by one author and "Same" by another are two books, and so are two
// recordings of one: a shared title trashes nothing on its own.
func TestMergeNoVGDuplicates_SharedTitleAloneTrashesNothing(t *testing.T) {
	for _, grouped := range []bool{true, false} {
		for name, authors := range map[string][2]string{
			"different authors":          {"Ann Lee", "Bo Rae"},
			"same author, other audio":   {"Ann Lee", "Ann Lee"},
			"unknown author, own audio":  {"Ann Lee", ""},
			"no authors, two recordings": {"", ""},
		} {
			for _, dry := range []bool{true, false} {
				s, root := novgFixture(t, authors[0], authors[1], grouped)
				res, err := MergeNoVGDuplicates(s, root, dry)
				if err != nil {
					t.Fatal(err)
				}
				if res.SoftDeleted != 0 {
					t.Errorf("%s grouped=%v dry=%v: SoftDeleted = %d, want 0", name, grouped, dry, res.SoftDeleted)
				}
				bothLive(t, s)
			}
		}
	}
}

// Control: the same author's second row holding a copy of the same file goes.
func TestMergeNoVGDuplicates_SameAudioSameAuthorStillMerges(t *testing.T) {
	s, root := novgFixture(t, "Ann Lee", "Ann Lee", true)
	rows, err := s.GetBookFiles("D")
	if err != nil {
		t.Fatal(err)
	}
	rows[0].FileHash = "hash-P"
	if err := s.UpdateBookFile(rows[0].ID, &rows[0]); err != nil {
		t.Fatal(err)
	}
	res, err := MergeNoVGDuplicates(s, root, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.SoftDeleted != 1 {
		t.Errorf("SoftDeleted = %d, want 1: %+v", res.SoftDeleted, res)
	}
}

// One missing chapter is a repair to make, not a reason to trash the other
// nineteen. Only a book with no audio left is marked for deletion.
func TestFindBrokenSegmentBooks_BookWithAudioLeftIsNotTrashed(t *testing.T) {
	prev := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest("") })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })

	partial, moved, gone := t.TempDir(), t.TempDir(), t.TempDir()
	here := writeFile(t, partial, "01.m4b", "audio")
	writeFile(t, moved, "renamed.m4b", "audio") // on disk, named by no row
	s := newFakeStore()
	add := func(id, dir string, files ...string) {
		s.books = append(s.books, database.BookCore{ID: id, Title: id, FilePath: dir})
		s.byID[id] = &database.Book{ID: id, Title: id, FilePath: dir}
		for _, p := range files {
			s.files[id] = append(s.files[id], database.BookFile{BookID: id, FilePath: p})
		}
	}
	add("partial", partial, here, filepath.Join(partial, "02.m4b"))
	add("moved", moved, filepath.Join(moved, "old.m4b"))
	add("gone", gone, filepath.Join(gone, "01.m4b"))

	res, err := FindBrokenSegmentBooks(s, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.BrokenBooks != 3 {
		t.Errorf("BrokenBooks = %d, want all 3 reported", res.BrokenBooks)
	}
	for id, want := range map[string]bool{"partial": false, "moved": false, "gone": true} {
		s.lock()
		b := s.byID[id]
		if u := s.updated[id]; u != nil {
			b = u
		}
		s.unlock()
		if b.IsSoftDeleted() != want {
			t.Errorf("%s: trashed = %v, want %v", id, b.IsSoftDeleted(), want)
		}
	}
}
