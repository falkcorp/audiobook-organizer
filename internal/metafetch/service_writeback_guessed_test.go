// file: internal/metafetch/service_writeback_guessed_test.go
// guid: 6019c981-a93d-476b-b6ff-d43bbab52b6f

package metafetch

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWriteBack_GuessedValuesAreWritten writes to real files that lack a tag
// the reader guesses from another one, with the guess equal to the book's
// value. The tag must reach the file, because the write replaces what it was
// guessed from. A second pass has nothing to do.
func TestWriteBack_GuessedValuesAreWritten(t *testing.T) {
	seriesID, seq := 7, 8
	store := &database.MockStore{GetSeriesByIDFunc: func(int) (*database.Series, error) {
		return &database.Series{ID: seriesID, Name: "Fates Parallel"}, nil
	}}
	book := &database.Book{ID: "b1", SeriesID: &seriesID, SeriesSequence: &seq}
	for _, tc := range []struct {
		name string
		file map[string]any
		want map[string]string // property -> value
	}{
		{"series from the album prefix, number from the title",
			map[string]any{"album": "Fates Parallel - Part One", "title": "Fates Parallel Book 8", "artist": "Author"},
			map[string]string{"SERIES": "Fates Parallel", "SERIES_INDEX": "8"}},
		{"series and number from the album",
			map[string]any{"album": "Fates Parallel, Vol. 8", "title": "Part One", "artist": "Author"},
			map[string]string{"SERIES": "Fates Parallel", "SERIES_INDEX": "8"}},
		{"title from the album",
			map[string]any{"album": "New Title", "artist": "Author"},
			map[string]string{"TITLE": "New Title"}},
	} {
		for _, f := range []struct{ file, codec string }{
			{"guess.m4b", "aac"}, {"guess.mp3", "libmp3lame"}, {"guess.opus", "libopus"}, {"guess.flac", "flac"},
		} {
			t.Run(tc.name+"/"+f.file, func(t *testing.T) {
				path := makeTestAudioFormat(t, f.file, f.codec)
				write := func(tags map[string]any) {
					t.Helper()
					require.NoError(t, metadata.WriteMetadataToFileAtomic(path, tags, fileops.OperationConfig{},
						fileops.WriteTagsSafeOptions{}, tagger.SafeWriteDeps{}))
				}
				write(tc.file)
				tagMap := NewService(store).BuildFullTagMap(book, "New Title", "New Title", "Author", "Reader", 0, "")
				write(FilterUnchangedTags(path, tagMap))

				raw, err := metadata.ReadRawTags(path)
				require.NoError(t, err)
				for prop, want := range tc.want {
					assert.Equal(t, []string{want}, raw[prop], prop)
				}
				assert.Empty(t, FilterUnchangedTags(path, tagMap), "a second pass would write again")
			})
		}
	}
}

// TestWriteBack_NarratorGuessedFromArtist: the artist tag names the narrator,
// so the reader takes it for one. Writing the author replaces that tag.
func TestWriteBack_NarratorGuessedFromArtist(t *testing.T) {
	path := makeTestAudioFormat(t, "narrator.m4b", "aac")
	require.NoError(t, metadata.WriteTagProperties(path, map[string]string{"artist_tag_only": "Reader", "album_artist": "Old Author"}))
	tagMap := NewService(&database.MockStore{}).BuildFullTagMap(&database.Book{ID: "b1"}, "Album", "Title", "Author", "Reader", 0, "")

	assert.Equal(t, "Reader", FilterUnchangedTags(path, tagMap)["narrator"])
}
