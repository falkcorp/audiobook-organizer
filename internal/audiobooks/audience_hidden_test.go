// file: internal/audiobooks/audience_hidden_test.go
// guid: 0afc24ab-0932-4c97-8d49-9977cfb2a5f2

package audiobooks

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func as(a audience.Audience) context.Context {
	return audience.WithResolver(context.Background(), func() audience.Audience { return a })
}

func TestHiddenFrom(t *testing.T) {
	store, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.WaitForWarmup()
	yes, no := true, false
	for _, b := range []database.Book{
		{ID: "plain"},
		{ID: "hidden", HiddenFromOthers: true},
		{ID: "hidden-copy", HiddenFromOthers: true, IsPrimaryVersion: &no},
		{ID: "hidden-trashed", HiddenFromOthers: true, MarkedForDeletion: &yes},
		{ID: "explicit", Explicit: &yes},
		{ID: "shared", HiddenFromOthers: true, SharedWith: []string{"u1"}},
	} {
		b.Title, b.FilePath = b.ID, "/lib/"+b.ID
		_, err := store.CreateBook(&b)
		require.NoError(t, err)
	}
	for name, tc := range map[string]struct {
		ctx  context.Context
		want []string
	}{
		"owner":       {as(audience.Everything), nil},
		"no resolver": {context.Background(), []string{"explicit", "hidden", "hidden-copy", "hidden-trashed", "shared"}},
		"explicit":    {as(audience.Explicit), []string{"hidden", "hidden-copy", "hidden-trashed", "shared"}},
		"shared with": {as(audience.Clean.WithViewer("u1")), []string{"explicit", "hidden", "hidden-copy", "hidden-trashed"}},
	} {
		got, err := HiddenFrom(tc.ctx, store)
		require.NoError(t, err, name)
		require.Equal(t, tc.want, slices.Sorted(maps.Keys(got)), name)
	}

	_, err = HiddenFrom(context.Background(), struct{}{})
	require.Error(t, err, "a store that cannot say what is hidden fails closed")
	set, err := HiddenFrom(as(audience.Everything), struct{}{})
	require.NoError(t, err)
	require.Nil(t, set)
}
