// file: internal/organizer/organized_version_writeback_test.go
// guid: 8eea5b3c-7be2-4f84-a629-aca6c5044dbb

package organizer

import (
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// newWritebackTestBook seeds one book in store with denormalized Author and
// Series populated, mirroring the shape a full-fidelity Pebble row has in
// production before it is ever passed through the memdb-slim projection.
//
// It then immediately re-reads the row via GetBookByID and hard-fails if
// Author/Series did not persist. Without this check, a later nil Author on
// the original book after CreateOrganizedVersion would be ambiguous: did
// the write-back wipe it, or did CreateBook/Pebble simply never persist a
// denormalized Author in the first place? Asserting the baseline here makes
// the later survival check unambiguous — a post-write-back nil can only
// be the write-back's doing.
func newWritebackTestBook(t *testing.T, store *database.PebbleStore) *database.Book {
	t.Helper()

	// SeriesID is set beside the object: a write holds Series to SeriesID, so
	// an object with no link would be dropped (the shape production rows have).
	// The series row exists first: a book write refuses a series_id that names
	// no series.
	seriesRow, err := store.CreateSeries("Original Series", nil)
	if err != nil {
		t.Fatalf("CreateSeries: %v", err)
	}
	seriesID := seriesRow.ID
	created, err := store.CreateBook(&database.Book{
		Title:    "Writeback Probe",
		FilePath: filepath.Join(t.TempDir(), "original.m4b"),
		Author:   &database.Author{ID: 1, Name: "Original Author"},
		SeriesID: &seriesID,
		Series:   &database.Series{ID: seriesRow.ID, Name: "Original Series"},
	})
	if err != nil {
		t.Fatalf("CreateBook: %v", err)
	}

	seeded, err := store.GetBookByID(created.ID)
	if err != nil {
		t.Fatalf("GetBookByID (post-seed baseline): %v", err)
	}
	if seeded == nil {
		t.Fatalf("GetBookByID (post-seed baseline) returned nil for %q", created.ID)
	}
	if seeded.Author == nil || seeded.Series == nil {
		t.Fatalf("fixture bug: seeded book has nil Author/Series before any write-back — Author=%v Series=%v", seeded.Author, seeded.Series)
	}

	return seeded
}

// TestCreateOrganizedVersion_OriginalDemotedToNonPrimary proves the
// version-group demotion invariant holds against a real PebbleStore:
// after CreateOrganizedVersion runs, the original book must end up with
// VersionGroupID set, IsPrimaryVersion=false, and LibraryState=
// "organized_source", whatever happens to Author/Series (STOREFID W5d-1).
func TestCreateOrganizedVersion_OriginalDemotedToNonPrimary(t *testing.T) {
	store, err := database.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	store.WaitForWarmup()
	t.Cleanup(func() { _ = store.Close() })

	svc := NewService(store)

	seeded := newWritebackTestBook(t, store)

	// Build the SLIM projection the production write-back path sends:
	// GetAllBooksCore -> ToBook nils the heavy/denormalized fields.
	slim := *seeded
	slim.Author = nil
	slim.Series = nil
	slim.Description = nil

	newPath := filepath.Join(t.TempDir(), "organized.m4b")
	if _, err := svc.CreateOrganizedVersion(&slim, &Landing{Path: newPath}, "", &noopLogger{}); err != nil {
		t.Fatalf("CreateOrganizedVersion: %v", err)
	}

	got, err := store.GetBookByID(seeded.ID)
	if err != nil {
		t.Fatalf("GetBookByID: %v", err)
	}
	if got == nil {
		t.Fatalf("GetBookByID returned nil for original book %q", seeded.ID)
	}

	if got.VersionGroupID == nil || *got.VersionGroupID == "" {
		t.Errorf("VersionGroupID not set on original: got %v", got.VersionGroupID)
	}
	if got.IsPrimaryVersion == nil {
		t.Fatalf("IsPrimaryVersion is nil on original")
	}
	if *got.IsPrimaryVersion != false {
		t.Errorf("IsPrimaryVersion = %v, want false", *got.IsPrimaryVersion)
	}
	if got.LibraryState == nil {
		t.Fatalf("LibraryState is nil on original")
	}
	if *got.LibraryState != "organized_source" {
		t.Errorf("LibraryState = %q, want %q", *got.LibraryState, "organized_source")
	}
}

// TestCreateOrganizedVersion_RecordsOrganizeProvenance proves the Bug-2
// import-provenance fix: CreateOrganizedVersion moves the file from the original
// path to newPath, and that source path is known here, so it must record an
// "organize" path-change on the new book carrying the real old → new. Without it
// the change log only shows CreateBook's empty-from "import" marker and drops
// where the file was organized FROM.
func TestCreateOrganizedVersion_RecordsOrganizeProvenance(t *testing.T) {
	store, err := database.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	store.WaitForWarmup()
	t.Cleanup(func() { _ = store.Close() })

	svc := NewService(store)

	seeded := newWritebackTestBook(t, store)
	oldPath := seeded.FilePath

	newPath := filepath.Join(t.TempDir(), "organized.m4b")
	created, err := svc.CreateOrganizedVersion(seeded, &Landing{Path: newPath}, "", &noopLogger{})
	if err != nil {
		t.Fatalf("CreateOrganizedVersion: %v", err)
	}

	history, err := store.GetBookPathHistory(created.ID)
	if err != nil {
		t.Fatalf("GetBookPathHistory: %v", err)
	}

	var foundOrganize, foundImport bool
	for _, ph := range history {
		switch ph.ChangeType {
		case "organize":
			foundOrganize = true
			if ph.OldPath != oldPath {
				t.Errorf("organize OldPath = %q, want %q (the real source path)", ph.OldPath, oldPath)
			}
			if ph.NewPath != newPath {
				t.Errorf("organize NewPath = %q, want %q", ph.NewPath, newPath)
			}
		case "import":
			foundImport = true
		}
	}
	if !foundOrganize {
		t.Errorf("no organize path-change recorded for organized book %q; history=%+v", created.ID, history)
	}
	if !foundImport {
		t.Errorf("expected CreateBook import path-change to still be present; history=%+v", history)
	}
}

// TestCreateOrganizedVersion_AuthorSeriesSurviveOriginalWriteback is the
// regression test for the slim write-back wiping the original book's
// denormalized Author/Series (STOREFID W5d-1, fixed in #1893).
func TestCreateOrganizedVersion_AuthorSeriesSurviveOriginalWriteback(t *testing.T) {
	store, err := database.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	store.WaitForWarmup()
	t.Cleanup(func() { _ = store.Close() })

	svc := NewService(store)

	seeded := newWritebackTestBook(t, store)

	slim := *seeded
	slim.Author = nil
	slim.Series = nil
	slim.Description = nil

	newPath := filepath.Join(t.TempDir(), "organized.m4b")
	if _, err := svc.CreateOrganizedVersion(&slim, &Landing{Path: newPath}, "", &noopLogger{}); err != nil {
		t.Fatalf("CreateOrganizedVersion: %v", err)
	}

	got, err := store.GetBookByID(seeded.ID)
	if err != nil {
		t.Fatalf("GetBookByID: %v", err)
	}
	if got == nil {
		t.Fatalf("GetBookByID returned nil for original book %q", seeded.ID)
	}

	if got.Author == nil || got.Series == nil {
		t.Fatalf("slim write-back wiped the original book's Author/Series: Author=%v Series=%v", got.Author, got.Series)
	}

	if got.Author.Name != seeded.Author.Name {
		t.Errorf("Author.Name = %q, want %q (survived write-back)", got.Author.Name, seeded.Author.Name)
	}
	if got.Series.Name != seeded.Series.Name {
		t.Errorf("Series.Name = %q, want %q (survived write-back)", got.Series.Name, seeded.Series.Name)
	}
}
