// file: internal/metafetch/service_writeback_genre_test.go
// guid: dfc486e2-2017-43f1-8d92-0f42ab0a14b4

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

// TestWriteBack_Genre writes a real file's genre and reads it back: the book's
// stored genres win, a file's own genre is kept when the book has none, and
// "Audiobook" goes only into a file without one. A second pass has nothing to do.
func TestWriteBack_Genre(t *testing.T) {
	stored := "Mystery, Thriller & Suspense; Science Fiction & Fantasy"
	blank := " "
	for _, tc := range []struct {
		name   string
		stored *string
		file   string
		want   string
	}{
		{"stored genres replace the file's", &stored, "Sociology", stored},
		{"stored genres replace the stand-in", &stored, "Audiobook", stored},
		{"file's genre is kept", nil, "Sociology", "Sociology"},
		{"blank stored genre counts as none", &blank, "Sociology", "Sociology"},
		{"file without a genre gets the stand-in", nil, "", "Audiobook"},
	} {
		for _, f := range []struct{ file, codec string }{
			{"genre.m4b", "aac"}, {"genre.mp3", "libmp3lame"}, {"genre.opus", "libopus"}, {"genre.flac", "flac"},
		} {
			t.Run(tc.name+"/"+f.file, func(t *testing.T) {
				path := makeTestAudioFormat(t, f.file, f.codec)
				write := func(tags map[string]any) {
					t.Helper()
					require.NoError(t, metadata.WriteMetadataToFileAtomic(path, tags, fileops.OperationConfig{},
						fileops.WriteTagsSafeOptions{}, tagger.SafeWriteDeps{}))
				}
				if tc.file != "" {
					write(map[string]any{"genre": tc.file})
				}
				svc := NewService(&database.MockStore{})
				tagMap := svc.BuildFullTagMap(&database.Book{ID: "b1", Genre: tc.stored}, "Album", "Title", "Author", "", 0, "")
				write(FilterUnchangedTags(path, tagMap))

				got, err := metadata.ExtractMetadata(path, nil)
				require.NoError(t, err)
				assert.Equal(t, tc.want, got.Genre)
				assert.NotContains(t, FilterUnchangedTags(path, tagMap), "genre", "a second pass would write the genre again")
			})
		}
	}
}
