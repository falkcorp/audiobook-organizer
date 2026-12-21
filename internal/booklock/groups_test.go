// file: internal/booklock/groups_test.go
// guid: 4a633d15-bbef-4e26-b565-caa8ddef648b

package booklock

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type fakeGroups struct {
	books  map[string]*database.Book
	groups map[string][]database.Book
	err    error
}

func (f *fakeGroups) GetBookByID(id string) (*database.Book, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.books[id], nil
}

func (f *fakeGroups) GetBooksByVersionGroup(gid string) ([]database.Book, error) {
	return f.groups[gid], nil
}

func grouped(id, gid string) *database.Book { return &database.Book{ID: id, VersionGroupID: &gid} }

func TestWithVersionGroups(t *testing.T) {
	big := make([]database.Book, MaxVersionGroup+1)
	for i := range big {
		big[i] = database.Book{ID: fmt.Sprintf("big-%02d", i)}
	}
	r := &fakeGroups{
		books: map[string]*database.Book{
			"a": grouped("a", "g1"), "b": {ID: "b"}, "c": grouped("c", "huge"),
		},
		groups: map[string][]database.Book{
			"g1":   {{ID: "a"}, {ID: "a-copy"}},
			"huge": big,
		},
	}
	got, err := WithVersionGroups(r, "b", "a", "gone")
	require.NoError(t, err)
	require.Equal(t, []string{"a", "a-copy", "b", "gone"}, got, "the group joins; a gone book stays alone")

	got, err = WithVersionGroups(r, "c")
	require.NoError(t, err)
	require.Equal(t, []string{"c"}, got, "a group past the cap is bad data: the book is locked alone")

	got, err = WithVersionGroups(nil, "z", "y")
	require.NoError(t, err)
	require.Equal(t, []string{"y", "z"}, got)

	_, err = WithVersionGroups(&fakeGroups{err: errors.New("down")}, "a")
	require.ErrorContains(t, err, "read book a for locking")
}

// A unit whose set grows while it waits releases, holds the larger set and
// asks again; it never holds two sets at once.
func TestHoldStableWith_RegrowsWithoutNesting(t *testing.T) {
	var held, maxHeld, holds int
	hold := func(_ context.Context, ids ...string) (func(), error) {
		holds++
		held++
		maxHeld = max(maxHeld, held)
		return func() { held-- }, nil
	}
	answers := [][]string{{"a"}, {"a", "b"}, {"b", "a"}}
	calls := 0
	rel, set, err := HoldStableWith(t.Context(), hold, func() ([]string, error) {
		ans := answers[min(calls, len(answers)-1)]
		calls++
		return ans, nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, set)
	require.Equal(t, 2, holds)
	require.Equal(t, 1, maxHeld, "a second set was taken while the first was held")
	rel()
	require.Zero(t, held)

	n := 0
	_, _, err = HoldStableWith(t.Context(), hold, func() ([]string, error) {
		n++
		return []string{fmt.Sprint(n)}, nil
	})
	require.ErrorIs(t, err, ErrSetUnstable)
	require.Zero(t, held, "an unstable unit left a hold behind")
}

func TestCovers(t *testing.T) {
	held := Set("a", "c")
	require.True(t, Covers(held, "c", "", "a"))
	require.False(t, Covers(held, "a", "b"))
}
