// file: internal/server/handlers/versions_unlink_pebble_test.go
// guid: ef10196f-b0bc-4f3c-ad71-fbd4a8e45982

package handlers_test

import (
	"net/http"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
)

// DELETE /audiobooks/:id/versions takes one book out of the version group it
// shares with :id. Both Unlink buttons called it while no such route existed.

func versionMember(id string, primary bool) *database.Book {
	return &database.Book{ID: id, Title: id, FilePath: "/lib/" + id, VersionGroupID: new("g1"), IsPrimaryVersion: new(primary)}
}

func unlink(t *testing.T, store handlers.VersionsStore, id, other string) (int, string) {
	t.Helper()
	c, _, res := versionsCall(id, `{"other_id":"`+other+`"}`)
	handlers.NewVersionsHandler(store).UnlinkAudiobookVersion(c)
	return res()
}

func wantStandsAlone(t *testing.T, store *database.PebbleStore, id string) {
	t.Helper()
	b := mustGetBook(t, store, id)
	if b.VersionGroupID != nil {
		t.Fatalf("%s is still in group %q", id, *b.VersionGroupID)
	}
	if b.IsPrimaryVersion == nil || !*b.IsPrimaryVersion {
		t.Fatalf("%s left its group without the primary flag: the library would hide it", id)
	}
}

func TestUnlinkAudiobookVersion_MemberLeavesAndPrimaryStays(t *testing.T) {
	store := openSplitStore(t)
	mustCreateBook(t, store, versionMember("a", true))
	mustCreateBook(t, store, versionMember("b", false))
	mustCreateBook(t, store, versionMember("c", false))

	if code, body := unlink(t, store, "a", "b"); code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", code, body)
	}
	wantStandsAlone(t, store, "b")
	if got := primariesIn(t, store, "g1"); len(got) != 1 || got[0] != "a" {
		t.Fatalf("g1 primaries = %v, want only a", got)
	}
}

// The files of these books are not on disk, so the ranked election holds the
// group. The books left behind must still get a primary, or none is listed.
func TestUnlinkAudiobookVersion_PrimaryLeavesAndGroupGetsAnother(t *testing.T) {
	store := openSplitStore(t)
	mustCreateBook(t, store, versionMember("a", true))
	mustCreateBook(t, store, versionMember("b", false))
	mustCreateBook(t, store, versionMember("c", false))

	if code, body := unlink(t, store, "b", "a"); code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", code, body)
	}
	wantStandsAlone(t, store, "a")
	if got := primariesIn(t, store, "g1"); len(got) != 1 {
		t.Fatalf("g1 primaries = %v, want exactly one", got)
	}
}

// A live book still marked as merged into a sibling stays hidden from
// Audiobookshelf. Unlinking says it is a different book, so the mark goes; a
// mark that names a book outside the group says nothing about this one.
func TestUnlinkAudiobookVersion_MergedMark(t *testing.T) {
	for _, tc := range []struct {
		name, into string
		kept       bool
	}{{"into a sibling", "a", false}, {"into another book", "elsewhere", true}} {
		t.Run(tc.name, func(t *testing.T) {
			store := openSplitStore(t)
			mustCreateBook(t, store, versionMember("a", true))
			b := versionMember("b", false)
			b.MergedIntoBookID = new(tc.into)
			mustCreateBook(t, store, b)

			if code, body := unlink(t, store, "a", "b"); code != http.StatusOK {
				t.Fatalf("want 200, got %d: %s", code, body)
			}
			if got := mustGetBook(t, store, "b").MergedIntoBookID; (got != nil) != tc.kept {
				t.Fatalf("merged mark = %v, want kept=%v", got, tc.kept)
			}
		})
	}
}

func TestUnlinkAudiobookVersion_Refusals(t *testing.T) {
	store := openSplitStore(t)
	mustCreateBook(t, store, versionMember("a", true))
	mustCreateBook(t, store, versionMember("b", false))
	mustCreateBook(t, store, &database.Book{ID: "solo", Title: "solo", FilePath: "/lib/solo"})
	mustCreateBook(t, store, &database.Book{ID: "solo2", Title: "solo2", FilePath: "/lib/solo2"})

	for _, tc := range []struct {
		name, id, other string
		want            int
	}{
		{"itself", "a", "a", http.StatusBadRequest},
		{"unknown book", "a", "nope", http.StatusNotFound},
		{"not in the group", "a", "solo", http.StatusConflict},
		{"two ungrouped books", "solo", "solo2", http.StatusConflict},
	} {
		if code, body := unlink(t, store, tc.id, tc.other); code != tc.want {
			t.Errorf("%s: want %d, got %d: %s", tc.name, tc.want, code, body)
		}
	}
	if got := primariesIn(t, store, "g1"); len(got) != 1 || got[0] != "a" {
		t.Fatalf("g1 primaries = %v after refusals, want only a", got)
	}
}

func TestUnlinkAudiobookVersion_FailedWriteChangesNothing(t *testing.T) {
	store := openSplitStore(t)
	mustCreateBook(t, store, versionMember("a", true))
	mustCreateBook(t, store, versionMember("b", false))

	code, body := unlink(t, failBookWriteStore{PebbleStore: store, failID: "a"}, "b", "a")
	if code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d: %s", code, body)
	}
	if got := primariesIn(t, store, "g1"); len(got) != 1 || got[0] != "a" {
		t.Fatalf("g1 primaries = %v, want only a", got)
	}
}
