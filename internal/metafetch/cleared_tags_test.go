// file: internal/metafetch/cleared_tags_test.go
// guid: 9adfadb6-8a04-46be-9f9f-818a36c044fa

package metafetch

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
)

// clearField stores the state an edit that empties a field leaves behind.
func clearField(t *testing.T, store *database.PebbleStore, bookID, field string, at time.Time) {
	t.Helper()
	require.NoError(t, store.UpsertMetadataFieldState(&database.MetadataFieldState{
		BookID: bookID, Field: field, OverrideValue: new(`""`), OverrideLocked: true, UpdatedAt: at,
	}))
}

// realFiles puts tagged, playable files in the fixture's folder and has the
// service write them for real.
func (f *editedBookFixture) realFiles(t *testing.T, tags map[string]any, names ...string) {
	t.Helper()
	metadata.SetMetadataExtractor(nil)
	f.svc.fileTagWrite = nil
	for _, n := range names {
		data, err := os.ReadFile(makeTestAudio(t, n))
		require.NoError(t, err)
		path := filepath.Join(f.dir, n)
		require.NoError(t, os.WriteFile(path, data, 0o600))
		require.NoError(t, metadata.WriteMetadataToFileAtomic(path, tags, fileops.OperationConfig{},
			fileops.WriteTagsSafeOptions{}, tagger.SafeWriteDeps{}))
	}
}

func rawTags(t *testing.T, path string) map[string][]string {
	t.Helper()
	raw, err := metadata.ReadRawTags(path)
	require.NoError(t, err)
	return raw
}

func TestWriteBack_RemovesClearedFields_RealFile(t *testing.T) {
	old := map[string]any{"title": "T", "album": "T", "series": "Junk 04", "series_index": 4,
		"narrator": "read by narrator", "isbn13": "9780000000002"}
	for name, files := range map[string][]string{
		"single file": {"01.m4b"},
		"multi file":  {"01.m4b", "02.m4b"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEditedBookFixture(t, files...)
			f.realFiles(t, old, files...)
			b := f.book(t, "Edited Title", files...)
			clearField(t, f.store, b.ID, database.FieldKeySeriesName, time.Now())
			clearField(t, f.store, b.ID, database.FieldKeyNarrator, time.Now())

			n, err := f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
			require.NoError(t, err)
			require.Equal(t, len(files), n)
			for _, file := range files {
				raw := rawTags(t, filepath.Join(f.dir, file))
				for _, gone := range []string{"SERIES", "SERIES_INDEX", "GROUPING", "NARRATOR", "PERFORMER"} {
					require.NotContains(t, raw, gone)
				}
				require.Equal(t, []string{"Edited Title"}, raw["ALBUM"])
				require.Contains(t, raw, "ISBN13", "an empty field nobody cleared keeps the file's tag")
			}

			n, err = f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
			require.NoError(t, err)
			require.Zero(t, n, "nothing is left to write")
		})
	}
}

func TestClearedTagKeys(t *testing.T) {
	f := newEditedBookFixture(t)
	b, err := f.store.CreateBook(&database.Book{Title: "B", FilePath: f.dir, Publisher: new("Tor")})
	require.NoError(t, err)
	clearField(t, f.store, b.ID, database.FieldKeySeriesName, time.Now())
	clearField(t, f.store, b.ID, database.FieldKeyPublisher, time.Now())
	clearField(t, f.store, b.ID, database.FieldKeyNarrator, time.Now())
	// A blank that an old editor save stored: no proof of a clear.
	clearField(t, f.store, b.ID, database.FieldKeyLanguage, clearsTrustedSince.Add(-time.Hour))

	keys, err := f.svc.clearedTagKeys(b.ID, b, "")
	require.NoError(t, err)
	require.Equal(t, []string{"series", "narrator"}, keys, "the publisher has a value again, the language blank is old")

	keys, err = f.svc.clearedTagKeys(b.ID, b, "Someone From The Join")
	require.NoError(t, err)
	require.Equal(t, []string{"series"}, keys)
}

func TestWithClearedTags_LeavesTheSharedMapAlone(t *testing.T) {
	path := makeTestAudio(t, "a.m4a")
	require.NoError(t, metadata.WriteMetadataToFileAtomic(path, map[string]any{"title": "T", "series": "S"},
		fileops.OperationConfig{}, fileops.WriteTagsSafeOptions{}, tagger.SafeWriteDeps{}))
	shared := map[string]any{"title": "New"}
	out := withClearedTags(path, shared, []string{"series"})
	require.Equal(t, []string{"GROUPING", "SERIES"}, out[metadata.RemovePropertiesKey])
	require.Equal(t, map[string]any{"title": "New"}, shared)
	require.Equal(t, shared, withClearedTags(path+".missing", shared, []string{"series"}))
}
