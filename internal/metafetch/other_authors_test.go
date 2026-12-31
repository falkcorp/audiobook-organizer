// file: internal/metafetch/other_authors_test.go
// guid: 236ee4f1-53ad-4f03-983d-835e30218550

package metafetch

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/authority"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

type fakePeople struct {
	authority.Lookup
	roles map[string]map[authority.Role]authority.RoleStat
}

func (f fakePeople) Person(name string) *authority.Entry {
	r, ok := f.roles[name]
	if !ok {
		return nil
	}
	return &authority.Entry{Display: name, Roles: r}
}

func stat(n int) authority.RoleStat {
	return authority.RoleStat{Count: n, Tier: authority.TierA, ByTier: map[authority.Tier]int{authority.TierA: n}}
}

// What the card says about each current author is what applying the card does.
func TestOtherAuthors_AgreesWithTheApply(t *testing.T) {
	store, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	svc := NewService(store)

	book, ids := junkAuthoredBook(t, store, database.Book{Title: "Earthborn", FilePath: "/library/Homecoming/earthborn.m4b"},
		"Stefan Rudnicki", "Earthborn", "Peter Purves", "O. S. Card", "Orson Scott Card")
	cand := MetadataCandidate{Title: "Earthborn", Author: "Orson Scott Card", Narrator: "Stefan Rudnicki", Source: "audible"}
	people := fakePeople{authority.Empty(), map[string]map[authority.Role]authority.RoleStat{
		"Peter Purves": {authority.RoleNarrator: stat(9), authority.RoleAuthor: stat(3)},
	}}

	got, err := OtherAuthors(store, book, cand, "", people)
	require.NoError(t, err)
	require.Equal(t, []OtherAuthor{
		{ID: ids[0], Name: "Stefan Rudnicki", Drops: "narrator"},
		{ID: ids[1], Name: "Earthborn", Drops: "title"},
		{ID: ids[2], Name: "Peter Purves", Narrator: true},
	}, got)

	_, err = svc.ApplyMetadataCandidate(book.ID, cand, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"Orson Scott Card", "Peter Purves", "O. S. Card"}, creditNames(t, store, book.ID))

	none, err := OtherAuthors(store, book, MetadataCandidate{Title: "Earthborn"}, "", people)
	require.NoError(t, err)
	require.Empty(t, none, "a match with no author replaces nobody")
}

// Matches often carry every author in one string (2026-12-22: 458 credits on
// 271 live cards were offered for replacement by a match that names them).
func TestOtherAuthors_NamedInACombinedAuthorString(t *testing.T) {
	for match, credits := range map[string][]string{
		"Brandon Sanderson, Mary Robinette Kowal": {"Brandon Sanderson", "Mary Robinette Kowal"},
		"J.N. Chaney, Scott Moon":                 {"J. N. Chaney"},
		"James Falcon, Chris Ford & Wolfe Locke":  {"James Falcon", "Wolfe Locke"},
		"Ann Lee and Bo":                          {"Bo", "Ann Lee"},
		"Card, Orson Scott":                       {"Orson Scott Card"},
	} {
		t.Run(match, func(t *testing.T) {
			store, err := database.NewPebbleStore(t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			book, ids := junkAuthoredBook(t, store, database.Book{Title: "The Original", FilePath: "/library/original.m4b"}, credits...)
			cand := MetadataCandidate{Title: "The Original", Author: match, Narrator: credits[len(credits)-1], Source: "audible"}
			got, err := OtherAuthors(store, book, cand, "", authority.Empty())
			require.NoError(t, err)
			require.Empty(t, got)

			// A stale page can still ask: the named authors stay.
			_, err = NewService(store).ApplyMetadataCandidateWithOptions(book.ID, cand, nil, ApplyOptions{DropAuthors: ids})
			require.NoError(t, err)
			require.Subset(t, creditNames(t, store, book.ID), credits)
		})
	}
}

func TestApplyAuthorCredit_OwnerReplacesChosenAuthors(t *testing.T) {
	cand := MetadataCandidate{Title: "The Savages", Author: "Ian Stuart Black", Source: "audible"}
	for _, tc := range []struct {
		name     string
		credits  []string
		narrator string
		unlisted bool
		opts     ApplyOptions
		drop     int
		want     []string
	}{
		{name: "chosen author goes, co-author stays", credits: []string{"Peter Purves", "Real Coauthor"}, drop: 1,
			want: []string{"Ian Stuart Black", "Real Coauthor"}},
		{name: "author and narrator were swapped", credits: []string{"Peter Purves"}, narrator: "Ian Stuart Black", drop: 1,
			want: []string{"Ian Stuart Black"}},
		{name: "main author missing from the credits", credits: []string{"Peter Purves", "Real Coauthor"}, unlisted: true, drop: 1,
			want: []string{"Ian Stuart Black", "Real Coauthor"}},
		{name: "not chosen", credits: []string{"Peter Purves"},
			want: []string{"Peter Purves", "Ian Stuart Black"}},
		{name: "fill-only apply ignores the choice", credits: []string{"Peter Purves"}, drop: 1, opts: ApplyOptions{FillOnly: true},
			want: []string{"Peter Purves", "Ian Stuart Black"}},
		{name: "bulk replace ignores the choice", credits: []string{"Peter Purves"}, drop: 1, opts: ApplyOptions{OwnerReplace: true},
			want: []string{"Peter Purves", "Ian Stuart Black"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := database.NewPebbleStore(t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			svc := NewService(store)
			b := database.Book{Title: "The Savages", FilePath: "/library/savages.m4b"}
			if tc.narrator != "" {
				b.Narrator = &tc.narrator
			}
			book, ids := junkAuthoredBook(t, store, b, tc.credits...)
			if tc.unlisted {
				require.NoError(t, store.SetBookAuthors(book.ID, []database.BookAuthor{{BookID: book.ID, AuthorID: ids[1], Role: "author"}}))
			}
			before, primary := creditNames(t, store, book.ID), primaryName(t, store, book.ID)

			opts := tc.opts
			if tc.drop > 0 {
				opts.DropAuthors = ids[:tc.drop]
			}
			_, err = svc.ApplyMetadataCandidateWithOptions(book.ID, cand, nil, opts)
			require.NoError(t, err)
			require.Equal(t, tc.want, creditNames(t, store, book.ID))
			require.Equal(t, tc.want[0], primaryName(t, store, book.ID))

			_, err = svc.UndoLastApply(book.ID, nil)
			require.NoError(t, err)
			require.Equal(t, before, creditNames(t, store, book.ID), "undo restores the credits")
			require.Equal(t, primary, primaryName(t, store, book.ID), "undo restores the main author")
		})
	}
}
