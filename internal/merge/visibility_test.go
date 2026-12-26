// file: internal/merge/visibility_test.go
// guid: d51a7995-cc6d-4f80-b7b9-1fe275a19695

package merge

import (
	"slices"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary/vptest"
	"github.com/stretchr/testify/require"
)

func TestStrictestVisibility_OnlyNarrows(t *testing.T) {
	yes := true
	plain := &database.Book{ID: "p"}
	hidden := &database.Book{ID: "h", HiddenFromOthers: true, SharedWith: []string{"a", "b"}}
	explicit := &database.Book{ID: "e", Explicit: &yes, ExplicitSetBy: database.ExplicitSetByOwner, SharedWith: []string{"b", "c"}}

	v := strictestVisibility([]*database.Book{plain, nil})
	require.False(t, v.restricted)
	cp := *plain
	v.tighten(&cp)
	require.Equal(t, *plain, cp, "an unrestricted group writes nothing")

	v = strictestVisibility([]*database.Book{plain, hidden, explicit})
	require.True(t, v.restricted)
	cp = *plain
	v.tighten(&cp)
	require.True(t, cp.HiddenFromOthers, "a hidden copy hides the merged book")
	require.NotNil(t, cp.Explicit)
	require.True(t, *cp.Explicit)
	require.Equal(t, database.ExplicitSetByOwner, cp.ExplicitSetBy, "an owner's flag stays the owner's")
	require.Equal(t, []string{"b"}, cp.SharedWith, "shared only with users every restricted copy was shared with")
	require.True(t, v.changes(plain))
	require.False(t, v.changes(&cp))

	// The unrestricted copy's own shares never widen the result.
	wide := &database.Book{ID: "w", SharedWith: []string{"z"}}
	v = strictestVisibility([]*database.Book{wide, hidden})
	require.Equal(t, []string{"a", "b"}, v.sharedWith)
}

// A dedup merge of a copy the owner hid into an unhidden survivor must not
// show the book to everyone: every member, the listed one included, ends up
// hidden and shared only with the users the hidden copy was shared with.
func TestMergeBooks_KeepsTheNarrowestVisibility(t *testing.T) {
	f := combineUndoFixture(t)
	x := f.Book(t, vptest.Spec{ID: "x", Primary: "nil"})
	y := f.Book(t, vptest.Spec{ID: "y", Primary: "nil"})
	_, err := f.S.ModifyBook(y, func(b *database.Book) error {
		b.HiddenFromOthers = true
		b.SharedWith = []string{"u1"}
		return nil
	})
	require.NoError(t, err)

	res, err := NewService(f.S).MergeBooksWithOptions([]string{x, y}, x, MergeOptions{})
	require.NoError(t, err)
	for _, id := range []string{x, y, res.PrimaryID} {
		b, err := f.S.GetBookByID(id)
		require.NoError(t, err)
		require.True(t, b.HiddenFromOthers, "book %s", id)
		require.Equal(t, []string{"u1"}, b.SharedWith, "book %s", id)
	}
}

// A book that is restricted itself never gains a user from a source's shares.
func TestNarrowVisibility_KeepsTheBooksOwnLimits(t *testing.T) {
	source := &database.Book{HiddenFromOthers: true, SharedWith: []string{"u1", "u2"}}
	for _, tc := range []struct {
		book database.Book
		want []string
	}{
		{database.Book{}, []string{"u1", "u2"}},
		{database.Book{HiddenFromOthers: true}, nil},
		{database.Book{HiddenFromOthers: true, SharedWith: []string{"u2", "u3"}}, []string{"u2"}},
	} {
		NarrowVisibility(&tc.book, source)
		if !tc.book.HiddenFromOthers || !slices.Equal(tc.book.SharedWith, tc.want) {
			t.Errorf("hidden=%v shared=%v, want shared %v", tc.book.HiddenFromOthers, tc.book.SharedWith, tc.want)
		}
	}
}
