// file: internal/organizer/organized_version_added_at_test.go
// version: 1.0.0
// guid: 8f2c6a13-7d4e-4b90-a5e1-3c9b0d27f846
// last-edited: 2026-12-02

package organizer

import (
	"path/filepath"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Copy-organize mints a new row stamped created_at = organize time. Until
// 2026-12-02 that row also LOOKED newly added (every "added" surface read
// created_at), so an organize batch of old books took over AudioBooth's
// Recently Added. The copy must carry its source's added time.

func newAddedAtStore(t *testing.T) *database.PebbleStore {
	t.Helper()
	store, err := database.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	store.WaitForWarmup()
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// organizeCopyOf runs CreateOrganizedVersion on src the way the organize
// pipeline does (a page projection of the row, not the full stored row) and
// returns the copy as STORED, re-read from the store.
func organizeCopyOf(t *testing.T, store *database.PebbleStore, src *database.Book) *database.Book {
	t.Helper()
	stored, err := store.GetBookByID(src.ID)
	if err != nil || stored == nil {
		t.Fatalf("GetBookByID(source): %v", err)
	}
	core := stored.Core()
	projection := core.ToBook()
	// Make sure the copy's created_at is strictly later than the source's.
	time.Sleep(5 * time.Millisecond)
	created, err := NewService(store).CreateOrganizedVersion(&projection,
		&Landing{Path: filepath.Join(t.TempDir(), "organized.m4b")}, "", &noopLogger{})
	if err != nil {
		t.Fatalf("CreateOrganizedVersion: %v", err)
	}
	got, err := store.GetBookByID(created.ID)
	if err != nil || got == nil {
		t.Fatalf("GetBookByID(copy): %v", err)
	}
	return got
}

func TestCreateOrganizedVersion_CopyKeepsTheSourceAddedTime(t *testing.T) {
	store := newAddedAtStore(t)
	src, err := store.CreateBook(&database.Book{
		Title:    "Batman: The Long Halloween",
		FilePath: filepath.Join(t.TempDir(), "newbooks", "halloween.m4b"),
	})
	if err != nil {
		t.Fatalf("CreateBook: %v", err)
	}
	stored, err := store.GetBookByID(src.ID)
	if err != nil {
		t.Fatal(err)
	}
	srcCreated := *stored.CreatedAt

	got := organizeCopyOf(t, store, src)
	if got.CreatedAt == nil || !got.CreatedAt.After(srcCreated) {
		t.Fatalf("copy created_at = %v, want after the source's %v (it is the row's own creation)", got.CreatedAt, srcCreated)
	}
	if got.AddedAt == nil || !got.AddedAt.Equal(srcCreated) {
		t.Fatalf("copy AddedAt = %v, want the source's added time %v", got.AddedAt, srcCreated)
	}
	if eff := got.EffectiveAddedAt(); eff == nil || !eff.Equal(srcCreated) {
		t.Fatalf("copy EffectiveAddedAt = %v, want %v", eff, srcCreated)
	}
}

// A copy of a copy keeps the ORIGINAL added time, which the first copy
// carries in AddedAt, not the first copy's organize time.
func TestCreateOrganizedVersion_CopyOfACopyKeepsTheOriginalAddedTime(t *testing.T) {
	store := newAddedAtStore(t)
	src, err := store.CreateBook(&database.Book{
		Title:    "Batman: Hush",
		FilePath: filepath.Join(t.TempDir(), "newbooks", "hush.m4b"),
	})
	if err != nil {
		t.Fatalf("CreateBook: %v", err)
	}
	original, err := store.GetBookByID(src.ID)
	if err != nil {
		t.Fatal(err)
	}
	first := organizeCopyOf(t, store, src)
	second := organizeCopyOf(t, store, first)
	if second.AddedAt == nil || !second.AddedAt.Equal(*original.CreatedAt) {
		t.Fatalf("second copy AddedAt = %v, want the original's %v (not the first copy's organize time %v)",
			second.AddedAt, *original.CreatedAt, *first.CreatedAt)
	}
}
