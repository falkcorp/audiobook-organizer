// file: internal/audiobooks/hidden_names_test.go
// guid: 74a78c28-5797-45bd-a458-c2823bec9e49

package audiobooks

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func namesStore(t *testing.T) *database.PebbleStore {
	t.Helper()
	store, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.WaitForWarmup()
	orig := "Zebra Diary Final.m4b"
	for _, b := range []database.Book{
		{ID: "01PLAIN", Title: "Open Book", FilePath: "/lib/open/open.m4b"},
		{ID: "01HIDDEN", Title: "Zebra Diary", FilePath: "/lib/zd", HiddenFromOthers: true, OriginalFilename: &orig},
		{ID: "01NUMBER", Title: "1984", FilePath: "/lib/num/n.m4b", HiddenFromOthers: true},
	} {
		_, err := store.CreateBook(&b)
		require.NoError(t, err)
	}
	for _, p := range []string{"/lib/zd/01.mp3", "/elsewhere/zd-raw take.mp3"} {
		require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: "01HIDDEN", FilePath: p}))
	}
	return store
}

func TestHiddenNamesMentions(t *testing.T) {
	store := namesStore(t)
	owner, err := HiddenNamesFrom(as(audience.Everything), store)
	require.NoError(t, err)
	require.False(t, owner.Has("01HIDDEN"))
	require.False(t, owner.Mentions("Zebra Diary"))

	n, err := HiddenNamesFrom(as(audience.Clean), store)
	require.NoError(t, err)
	require.True(t, n.Has("01HIDDEN"))
	require.False(t, n.Has("01PLAIN"))
	for text, want := range map[string]bool{
		"merged Zebra Diary (Version 2)": true,
		"\"Zebra Diary\"":                true,
		"Zebra Diary":                    true,
		"book 01HIDDEN: failed":          true,
		"moved /lib/zd/01.mp3 to /x":     true,
		"moved /lib/zd":                  true,
		"wrote zd-raw take.mp3":          true,
		"upload Zebra Diary Final.m4b":   true,
		"Zebra Diaryish":                 false,
		"AZebra Diary":                   false,
		"/lib/zdx/01.mp3":                false,
		"/other/01.mp3":                  false,
		"1984 books scanned":             false,
		"Open Book":                      false,
		"":                               false,
	} {
		require.Equal(t, want, n.Mentions(text), text)
	}
	require.True(t, n.Mentions("fine", "Zebra Diary"), "any of the texts")

	_, err = HiddenNamesFrom(context.Background(), struct{}{})
	require.Error(t, err, "a store that cannot say what is hidden fails closed")
}

func TestHiddenNamesRedactJSON(t *testing.T) {
	n, err := HiddenNamesFrom(as(audience.Clean), namesStore(t))
	require.NoError(t, err)
	for in, want := range map[string]string{
		`{"done":2,"items":[{"book_id":"01HIDDEN","n":1},{"book_id":"01PLAIN","n":9007199254740993}]}`: `{"done":2,"items":[{"book_id":"01PLAIN","n":9007199254740993}]}`,
		`{"ids":["01HIDDEN","01PLAIN"],"by_book":{"01HIDDEN":{"a":1},"01PLAIN":{"a":2}}}`:              `{"by_book":{"01PLAIN":{"a":2}},"ids":["01PLAIN"]}`,
		`{"message":"merged Zebra Diary"}`:          `null`,
		`{"last":{"title":"Zebra Diary"},"done":1}`: `{"done":1}`,
		`"Zebra Diary"`:                 `null`,
		`[["01HIDDEN","01PLAIN"]]`:      `[["01PLAIN"]]`,
		`{"title":"Open Book",  "n":1}`: `{"title":"Open Book",  "n":1}`,
	} {
		require.Equal(t, want, string(n.RedactJSON(json.RawMessage(in))), in)
	}
	require.Equal(t, "null", string(n.RedactJSON([]byte("not json, Zebra Diary"))))
	require.Equal(t, "not json", string(n.RedactJSON([]byte("not json"))))
	require.Nil(t, n.RedactJSON(nil))
	var owner *HiddenNames
	require.Equal(t, `{"t":"Zebra Diary"}`, string(owner.RedactJSON([]byte(`{"t":"Zebra Diary"}`))))
}

func TestForgetHiddenAppliesAHideAtOnce(t *testing.T) {
	store := namesStore(t)
	ctx := as(audience.Clean)
	n, err := HiddenNamesFrom(ctx, store)
	require.NoError(t, err)
	require.False(t, n.Has("01PLAIN"))
	_, err = ExcludedFrom(store, audience.Clean)
	require.NoError(t, err)

	_, err = store.ModifyBookPreservingUpdatedAt("01PLAIN", func(b *database.Book) error {
		b.HiddenFromOthers = true
		return nil
	})
	require.NoError(t, err)
	ForgetHidden()

	set, err := HiddenFrom(ctx, store)
	require.NoError(t, err)
	require.True(t, set.Has("01PLAIN"))
	n, err = HiddenNamesFrom(ctx, store)
	require.NoError(t, err)
	require.True(t, n.Mentions("Open Book"))
	ex, err := ExcludedFrom(store, audience.Clean)
	require.NoError(t, err)
	require.Contains(t, ex.IDs(), "01PLAIN")
}
