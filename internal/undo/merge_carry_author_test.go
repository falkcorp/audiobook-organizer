// file: internal/undo/merge_carry_author_test.go
// version: 1.0.0
// guid: 5b9d2e71-3c4f-4a86-8e0d-1f6a7c3b9d42
// last-edited: 2026-12-04

package undo

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestDecodeMergeCarryAuthor(t *testing.T) {
	primary := 7
	zero := 0
	before := TitleRelinkCreditsSnapshot{AuthorID: nil, Credits: []database.BookAuthor{}}
	after := []database.BookAuthor{{BookID: "b1", AuthorID: 7, Role: "author", Position: 0}}
	old, _ := json.Marshal(before)
	good, _ := json.Marshal(MergeCarryAuthorMove{IntoAuthorID: 7, CreditsAfter: &after, PrimaryAfter: &primary})
	noCredits, _ := json.Marshal(MergeCarryAuthorMove{IntoAuthorID: 7, PrimaryAfter: &primary})
	noPrimary, _ := json.Marshal(MergeCarryAuthorMove{IntoAuthorID: 7, CreditsAfter: &after})
	wrongPrimary, _ := json.Marshal(MergeCarryAuthorMove{IntoAuthorID: 7, CreditsAfter: &after, PrimaryAfter: &zero})
	noAuthor, _ := json.Marshal(MergeCarryAuthorMove{CreditsAfter: &after, PrimaryAfter: &zero})
	row := func(oldV, newV string) *database.OperationChange {
		return &database.OperationChange{ID: "c1", BookID: "b1", ChangeType: ChangeTypeMergeCarryAuthor, OldValue: oldV, NewValue: newV}
	}

	snap, move, err := DecodeMergeCarryAuthor(row(string(old), string(good)))
	if err != nil || snap.AuthorID != nil || move.IntoAuthorID != 7 || move.CreditsAfter == nil || len(*move.CreditsAfter) != 1 {
		t.Fatalf("decode: snap=%+v move=%+v err=%v", snap, move, err)
	}
	if NotRestorableLabel(row(string(old), string(good))) != "" {
		t.Fatal("a well-formed row was labelled not restorable")
	}
	if p, ok := primaryRestoredBy(row(string(old), string(good))); !ok || p != nil {
		t.Fatalf("primaryRestoredBy = %v, %v; want the survivor's prior (unset) primary", p, ok)
	}
	for name, c := range map[string]*database.OperationChange{
		"bad snapshot":        row("{", string(good)),
		"bad move":            row(string(old), "["),
		"no credits written":  row(string(old), string(noCredits)),
		"no primary written":  row(string(old), string(noPrimary)),
		"primary is not into": row(string(old), string(wrongPrimary)),
		"no author named":     row(string(old), string(noAuthor)),
	} {
		if _, _, err := DecodeMergeCarryAuthor(c); RefusalReason(err) != ReasonOldValueUnparsable {
			t.Errorf("%s: %v, want %s", name, err, ReasonOldValueUnparsable)
		}
		if l := NotRestorableLabel(c); !strings.HasPrefix(l, ChangeTypeMergeCarryAuthor+":") {
			t.Errorf("%s: label %q", name, l)
		}
	}
}

// SnapshotLive marks the row's shape and says which snapshot authors the revert
// must find live: an absent field (the older two-step carry) means every one, as
// before; a present one (even empty) means only the listed.
func TestMergeCarryAuthorMove_SnapshotLive(t *testing.T) {
	live := []int{3, 5}
	none := []int{}
	for _, tc := range []struct {
		name      string
		move      MergeCarryAuthorMove
		oneCommit bool
		must      map[int]bool
	}{
		{"absent field: older row", MergeCarryAuthorMove{}, false, map[int]bool{3: true, 4: true, 5: true}},
		{"listed live", MergeCarryAuthorMove{SnapshotLive: &live}, true, map[int]bool{3: true, 4: false, 5: true}},
		{"present and empty: nothing was live", MergeCarryAuthorMove{SnapshotLive: &none}, true, map[int]bool{3: false, 4: false}},
	} {
		if got := tc.move.OneCommit(); got != tc.oneCommit {
			t.Errorf("%s: OneCommit = %v, want %v", tc.name, got, tc.oneCommit)
		}
		for id, want := range tc.must {
			if got := tc.move.SnapshotAuthorMustBeLive(id); got != want {
				t.Errorf("%s: SnapshotAuthorMustBeLive(%d) = %v, want %v", tc.name, id, got, want)
			}
		}
	}

	// The field survives the journal: an empty list is told from an absent one.
	after := []database.BookAuthor{{BookID: "b1", AuthorID: 7, Role: "author"}}
	primary := 7
	for name, in := range map[string]*[]int{"empty": &none, "listed": &live, "absent": nil} {
		raw, err := json.Marshal(MergeCarryAuthorMove{IntoAuthorID: 7, CreditsAfter: &after, PrimaryAfter: &primary, SnapshotLive: in})
		if err != nil {
			t.Fatal(err)
		}
		snap, _ := json.Marshal(TitleRelinkCreditsSnapshot{Credits: []database.BookAuthor{}})
		_, move, err := DecodeMergeCarryAuthor(&database.OperationChange{ID: "c1", BookID: "b1",
			ChangeType: ChangeTypeMergeCarryAuthor, OldValue: string(snap), NewValue: string(raw)})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if move.OneCommit() != (in != nil) {
			t.Errorf("%s: OneCommit = %v after a round trip", name, move.OneCommit())
		}
	}
}

// AuthorIsLive: a row of the author's own id is live; a missing row, or an
// answer under another id (a merged-away author's tombstone target), is not.
func TestAuthorIsLive(t *testing.T) {
	lookup := func(id int) (*database.Author, error) {
		switch id {
		case 1:
			return &database.Author{ID: 1, Name: "Dick Grayson"}, nil
		case 2:
			return &database.Author{ID: 1, Name: "Dick Grayson"}, nil
		}
		return nil, nil
	}
	for id, want := range map[int]bool{1: true, 2: false, 3: false} {
		got, err := AuthorIsLive(lookup, id)
		if err != nil || got != want {
			t.Errorf("AuthorIsLive(%d) = %v, %v; want %v", id, got, err, want)
		}
	}
	if _, err := AuthorIsLive(func(int) (*database.Author, error) { return nil, errors.New("store down") }, 1); err == nil {
		t.Error("a failed lookup must be an error, not a verdict")
	}
}
