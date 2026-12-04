// file: internal/undo/merge_carry_author_test.go
// version: 1.0.0
// guid: 5b9d2e71-3c4f-4a86-8e0d-1f6a7c3b9d42
// last-edited: 2026-12-04

package undo

import (
	"encoding/json"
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
