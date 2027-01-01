// file: internal/organizer/inplace_adopt_primary_test.go
// guid: 4f4622fb-20ad-4524-b306-603239b2e99e

package organizer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary/vptest"
)

// Issue #6170: an adopt made the copy at the target the primary even when that
// copy could not be listed, and hid the book that was.
func TestInPlaceAdopt_LeavesOneListedPrimary(t *testing.T) {
	type row struct {
		state   string
		primary string // "", "true" or "false"
		group   bool
		merged  string
		trashed bool
		gone    bool // its file is not on the disk
	}
	for name, tc := range map[string]struct {
		book, occupant row
		third          *row
		want           string
	}{
		"imported occupant": {
			book: row{state: "organized", primary: "true"}, occupant: row{state: "imported"}, want: "book"},
		"imported occupant that is primary in the same group": {
			book:     row{state: "organized", primary: "true", group: true},
			occupant: row{state: "imported", primary: "true", group: true}, want: "book"},
		"occupant merged into a third book": {
			book:     row{state: "organized", primary: "true", group: true},
			occupant: row{state: "organized", primary: "true", merged: "other"}, want: "book"},
		"listed occupant takes over": {
			book: row{state: "organized", primary: "true"}, occupant: row{state: "organized"}, want: "occupant"},
		"listed third copy stays": {
			book: row{state: "organized", primary: "false", group: true}, occupant: row{state: "imported"},
			third: &row{state: "organized", primary: "true"}, want: "third"},
		"third primary is imported": {
			book: row{state: "organized", primary: "false", group: true}, occupant: row{state: "imported"},
			third: &row{state: "imported", primary: "true"}, want: "book"},
		"third primary is merged away": {
			book: row{state: "organized", primary: "true", group: true}, occupant: row{state: "imported"},
			third: &row{state: "organized", primary: "true", merged: "other"}, want: "book"},
		"third primary is in the trash": {
			book: row{state: "organized", primary: "true", group: true}, occupant: row{state: "imported"},
			third: &row{state: "organized", primary: "true", trashed: true}, want: "book"},
		"third primary lost its file": {
			book: row{state: "organized", primary: "false", group: true}, occupant: row{state: "organized"},
			third: &row{state: "organized", primary: "true", gone: true}, want: "occupant"},
		"no copy can be listed": {
			book: row{state: "imported"}, occupant: row{state: "imported"}, want: "occupant"},
	} {
		t.Run(name, func(t *testing.T) {
			svc, store, root := setupInPlace(t)
			audio := filled(4096, 0xA1)
			set := func(id string, r row) {
				t.Helper()
				_, err := store.ModifyBook(id, func(b *database.Book) error {
					g, yes := "g", true
					b.LibraryState = &r.state
					if r.group {
						b.VersionGroupID = &g
					}
					if r.primary != "" {
						p := r.primary == "true"
						b.IsPrimaryVersion = &p
					}
					if r.merged != "" {
						b.MergedIntoBookID = &r.merged
					}
					if r.trashed {
						b.MarkedForDeletion = &yes
					}
					return nil
				})
				require.NoError(t, err)
			}
			addInPlaceBook(t, store, "other", "Other", filepath.Join(root, "other", "o.mp3"), filled(9, 1), nil, 0)
			b := addInPlaceBook(t, store, "book", "Title", filepath.Join(root, "old", "x.mp3"), audio, nil, 0)
			target := targetFor(t, svc, b)
			addInPlaceBook(t, store, "occupant", "Title", target, audio, nil, 0)
			set("book", tc.book)
			set("occupant", tc.occupant)
			if tc.third != nil {
				content := filled(4096, 0xA1)
				if tc.third.gone {
					content = nil
				}
				addInPlaceBook(t, store, "third", "Title", filepath.Join(root, "third", "t.mp3"), content, nil, 0)
				tc.third.group = true
				set("third", *tc.third)
			}
			fresh := func() *database.Book {
				got := getInPlaceBook(t, store, "book")
				got.Author = &database.Author{Name: "Some Author"}
				return got
			}

			cur := fresh()
			prior := boolPtrString(cur.IsPrimaryVersion)
			landing, err := svc.OrganizeOneBook(svc.newOrganizer(), cur, &noopLogger{})
			require.NoError(t, err)
			outcome, _, err := svc.CommitLanding(cur, landing, "op", &noopLogger{})
			require.NoError(t, err)
			require.Equal(t, LandingAdopted, outcome)

			after := fresh()
			require.NotNil(t, after.VersionGroupID)
			// A merged-away member is not listed, whatever its flag says.
			var listed []string
			for _, id := range (&vptest.Fixture{S: store}).LivePrimaries(t, *after.VersionGroupID) {
				if derefString(getInPlaceBook(t, store, id).MergedIntoBookID) == "" {
					listed = append(listed, id)
				}
			}
			require.Equal(t, []string{tc.want}, listed)
			require.Equal(t, after.IsPrimaryVersion, cur.IsPrimaryVersion, "the caller's book follows the stored one")

			changes, err := store.GetOperationChanges("op")
			require.NoError(t, err)
			seen := false
			for _, c := range changes {
				if c.BookID == "book" && c.FieldName == "is_primary_version" {
					seen = true
					require.Equal(t, prior, c.OldValue)
					require.Equal(t, boolPtrString(after.IsPrimaryVersion), c.NewValue)
				}
			}
			require.True(t, seen)

			// A book that stays primary is organized again on the next run.
			if tc.want == "book" {
				_, err = svc.OrganizeOneBook(svc.newOrganizer(), after, &noopLogger{})
				var conflict *DestinationConflictError
				require.ErrorAs(t, err, &conflict)
				require.Equal(t, OutcomeSkippedDurable, conflict.Category)
			}
			mustContent(t, b.FilePath, audio)
			mustContent(t, target, audio)
		})
	}
}
