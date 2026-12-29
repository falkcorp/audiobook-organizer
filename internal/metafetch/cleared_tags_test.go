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

// storeBlank stores an empty, locked override: what a clear leaves behind, and
// what an earlier build also stored for fields nobody touched.
func storeBlank(t *testing.T, store *database.PebbleStore, bookID, field string) {
	t.Helper()
	require.NoError(t, store.UpsertMetadataFieldState(&database.MetadataFieldState{
		BookID: bookID, Field: field, OverrideValue: new(`""`), OverrideLocked: true, UpdatedAt: time.Now(),
	}))
}

func recordChange(t *testing.T, store *database.PebbleStore, bookID, field, changeType string, from, to *string) {
	t.Helper()
	require.NoError(t, store.RecordMetadataChange(&database.MetadataChangeRecord{
		BookID: bookID, Field: field, ChangeType: changeType, PreviousValue: from, NewValue: to, ChangedAt: time.Now(),
	}))
}

// clearField is a person's clear of a field that held a value: the stored
// blank and its history row.
func clearField(t *testing.T, store *database.PebbleStore, bookID, field, historyField string) {
	t.Helper()
	storeBlank(t, store, bookID, field)
	recordChange(t, store, bookID, historyField, database.ChangeTypeManual, new(`"old value"`), new(`""`))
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
			clearField(t, f.store, b.ID, database.FieldKeySeriesName, database.HistoryFieldSeries)
			clearField(t, f.store, b.ID, database.FieldKeyNarrator, "narrator")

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
	clearField(t, f.store, b.ID, database.FieldKeySeriesName, database.HistoryFieldSeries)
	clearField(t, f.store, b.ID, database.FieldKeyPublisher, "publisher")
	clearField(t, f.store, b.ID, database.FieldKeyNarrator, "narrator")
	storeBlank(t, f.store, b.ID, database.FieldKeyLanguage) // no history: not a clear

	keys, err := f.svc.clearedTagKeys(b.ID, b, "")
	require.NoError(t, err)
	require.Equal(t, []string{"series", "narrator"}, keys, "the publisher has a value again, nobody cleared the language")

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

// An earlier build stored a blank override for fields the web editor sent empty
// and nobody touched. A fetch refreshes that row's date, so it can look new;
// the file's tag may be the only place the value is left.
func TestWriteBack_KeepsTheTagOfAnOldEditorBlankAfterAFetch_RealFile(t *testing.T) {
	f := newEditedBookFixture(t, "01.m4b")
	f.realFiles(t, map[string]any{"title": "T", "narrator": "Real Reader"}, "01.m4b")
	b := f.book(t, "Edited Title", "01.m4b")
	storeBlank(t, f.store, b.ID, database.FieldKeyNarrator)
	recordChange(t, f.store, b.ID, "narrator", "override", nil, new(`""`))
	f.svc.persistFetchedMetadata(b.ID, metadata.BookMetadata{Title: "Edited Title", Narrator: "Fetched Reader"})
	state, err := LoadStateSnapshot(f.store, b.ID)
	require.NoError(t, err)
	require.Equal(t, "Fetched Reader", state[database.FieldKeyNarrator].FetchedValue)
	require.Equal(t, "", state[database.FieldKeyNarrator].OverrideValue)

	_, err = f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
	require.NoError(t, err)
	raw := rawTags(t, filepath.Join(f.dir, "01.m4b"))
	require.Equal(t, []string{"Edited Title"}, raw["ALBUM"])
	require.Equal(t, []string{"Real Reader"}, raw["NARRATOR"])
}

func TestClearedByHand(t *testing.T) {
	val, none := new(`"Someone"`), new(`""`)
	at := time.Now()
	row := func(age int, changeType string, from, to *string) database.MetadataChangeRecord {
		return database.MetadataChangeRecord{Field: "narrator", ChangeType: changeType, PreviousValue: from, NewValue: to,
			ChangedAt: at.Add(-time.Duration(age) * time.Hour)}
	}
	manual := database.ChangeTypeManual
	for name, tc := range map[string]struct {
		rows []database.MetadataChangeRecord
		want bool
	}{
		"no history":                 {nil, false},
		"a clear":                    {[]database.MetadataChangeRecord{row(1, manual, val, none)}, true},
		"an old editor blank":        {[]database.MetadataChangeRecord{row(1, "override", nil, none)}, false},
		"a blank save after a clear": {[]database.MetadataChangeRecord{row(1, "override", nil, none), row(2, manual, val, none)}, true},
		"set again after the clear":  {[]database.MetadataChangeRecord{row(1, "fetched", none, val), row(2, manual, val, none)}, false},
		"emptied by a job":           {[]database.MetadataChangeRecord{row(1, "fetched", val, none)}, false},
	} {
		require.Equal(t, tc.want, clearedByHand(tc.rows, "narrator"), name)
	}
	require.False(t, clearedByHand([]database.MetadataChangeRecord{row(1, manual, val, none)}, "publisher"))
}

// A cleared series number, year or print year leaves the files; a cleared genre
// goes back to the stand-in every file without a genre gets. None of them stores
// a blank override, so the history alone says a person did it.
func TestWriteBack_RemovesClearedNumberYearAndGenre_RealFile(t *testing.T) {
	old := map[string]any{"title": "T", "album": "T", "series": "Saga", "series_index": 4, "year": 1999, "genre": "Mystery", "print_year": "1950"}
	setup := func(t *testing.T) (*editedBookFixture, *database.Book) {
		f := newEditedBookFixture(t, "01.m4b")
		f.realFiles(t, old, "01.m4b")
		b := f.book(t, "Edited Title", "01.m4b")
		s, err := f.store.CreateSeries("Saga", nil)
		require.NoError(t, err)
		b, err = f.store.ModifyBook(b.ID, func(row *database.Book) error { row.SeriesID = &s.ID; return nil })
		require.NoError(t, err)
		return f, b
	}
	write := func(t *testing.T, f *editedBookFixture, id string) map[string][]string {
		_, err := f.svc.WriteBackEditedBook(context.Background(), id, Interactive)
		require.NoError(t, err)
		return rawTags(t, filepath.Join(f.dir, "01.m4b"))
	}

	t.Run("never cleared", func(t *testing.T) {
		f, b := setup(t)
		raw := write(t, f, b.ID)
		require.Equal(t, []string{"4"}, raw["SERIES_INDEX"])
		require.Equal(t, []string{"1999"}, raw["DATE"])
		require.Equal(t, []string{"Mystery"}, raw["GENRE"])
		require.Contains(t, raw, metadata.TagPrintYear)
	})
	t.Run("cleared", func(t *testing.T) {
		f, b := setup(t)
		manual := database.ChangeTypeManual
		recordChange(t, f.store, b.ID, database.HistoryFieldSeriesNo, manual, new("4"), new(`""`))
		recordChange(t, f.store, b.ID, "audiobook_release_year", manual, new("1999"), new(`""`))
		recordChange(t, f.store, b.ID, "print_year", manual, new("1950"), new("0"))
		clearField(t, f.store, b.ID, database.FieldKeyGenre, "genre")
		raw := write(t, f, b.ID)
		for _, gone := range []string{"SERIES_INDEX", "DATE", metadata.TagPrintYear} {
			require.NotContains(t, raw, gone)
		}
		require.Equal(t, []string{"Saga"}, raw["SERIES"], "the series itself stays")
		require.Equal(t, []string{defaultGenreTag}, raw["GENRE"])

		n, err := f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
		require.NoError(t, err)
		require.Zero(t, n, "nothing is left to write")
	})
	t.Run("one year of two", func(t *testing.T) {
		f, b := setup(t)
		_, err := f.store.ModifyBook(b.ID, func(row *database.Book) error { row.PrintYear = new(1950); return nil })
		require.NoError(t, err)
		recordChange(t, f.store, b.ID, "audiobook_release_year", database.ChangeTypeManual, new("1999"), new(`""`))
		raw := write(t, f, b.ID)
		require.Equal(t, []string{"1950"}, raw["DATE"], "the book's year takes over")
	})
}
