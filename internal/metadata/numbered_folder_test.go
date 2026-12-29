// file: internal/metadata/numbered_folder_test.go
// guid: e9028090-0c98-4c36-ad35-80b34724cb10

package metadata

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// A numbered folder's title is the book's name, never the number or the author
// in front of it, whichever of the folder and the album tag holds the name.
func TestAssembleBookMetadata_NumberedFolder(t *testing.T) {
	prevExts := config.Get().SupportedExtensions
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = prevExts }) })
	t.Cleanup(func() { SetMetadataExtractor(nil) })

	known := func(names ...string) func(string) bool {
		return func(s string) bool {
			for _, n := range names {
				if n == s {
					return true
				}
			}
			return false
		}
	}
	for _, c := range []struct {
		name, folder, artist, album, series string
		guessed                             bool
		ev                                  NameEvidence
		title, wantSeries                   string
		position                            int
	}{
		{name: "number, album repeats the name", folder: "23 - The Example", artist: "Ann Writer", album: "The Example", series: "The Example", guessed: true,
			title: "The Example"},
		{name: "number, person-shaped name", folder: "23 - Night Falls", artist: "Ann Writer", album: "Night Falls", series: "Night Falls", guessed: true,
			title: "Night Falls"},
		{name: "number is the place in a tagged series", folder: "23 - The Example", artist: "Ann Writer", album: "The Example", series: "Long Series",
			title: "The Example", wantSeries: "Long Series", position: 23},
		{name: "number, series slot behind it", folder: "02 - Long Series 05 - The Example", artist: "Ann Writer",
			title: "The Example", wantSeries: "Long Series", position: 5},
		{name: "number alone, name in the album", folder: "23", artist: "Ann Writer", album: "Long Series 23 - The Example", series: "Long Series 23", guessed: true,
			title: "The Example", wantSeries: "Long Series 23"},
		{name: "number alone, album is the disc", folder: "23", artist: "Ann Writer", album: "Disc 2", title: "23"},
		{name: "number alone, album is the author", folder: "23", artist: "Ann Writer", album: "Writer, Ann", title: "23"},
		{name: "a number behind a tagline is the name", folder: "300 - A LitRPG Adventure", artist: "Ann Writer", title: "300"},
		{name: "a number before a chapter is no name", folder: "23 - Chapter 4", artist: "Ann Writer", title: "23"},
		{name: "author last-first", folder: "Writer, Ann - SHORT 01 - The Example", artist: "Ann Writer", album: "Long Series 01 - The Example", series: "Long Series 01", guessed: true,
			title: "The Example", wantSeries: "Long Series 01", position: 1},
		{name: "author last-first, person-shaped name", folder: "Writer, Ann - SHORT 01 - Night Falls", artist: "Ann Writer",
			title: "Night Falls", wantSeries: "SHORT", position: 1},
		{name: "author first-last, person-shaped name", folder: "Ann Writer - Night Falls", artist: "Writer, Ann", title: "Night Falls"},
		{name: "known author without tags", folder: "Ann Writer - Night Falls", ev: NameEvidence{IsKnownAuthor: known("Ann Writer")}, title: "Night Falls"},
		{name: "title then author", folder: "Night Falls - Ann Writer", artist: "Ann Writer", title: "Night Falls"},
		{name: "title then author, artist tag holds the title", folder: "Night Falls - Ann Writer", artist: "Night Falls",
			ev: NameEvidence{IsKnownAuthor: known("Ann Writer")}, title: "Night Falls"},
		{name: "folder named for the author, name in the album", folder: "Writer, Ann", artist: "Ann Writer", album: "The Example", series: "The Example", guessed: true,
			title: "The Example"},
		{name: "artist tag holds the series", folder: "Harry Potter - The Example", artist: "Harry Potter", ev: NameEvidence{IsKnownSeries: known("Harry Potter")},
			title: "Harry Potter"},
		{name: "a series tag may repeat the title", folder: "The Example", artist: "Ann Writer", album: "The Example", series: "The Example",
			title: "The Example", wantSeries: "The Example"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), c.folder)
			require.NoError(t, os.Mkdir(dir, 0o755))
			tags := map[string]Metadata{}
			for _, f := range []string{"01.mp3", "02.mp3"} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644))
				tags[f] = Metadata{Title: "Scene " + f, Artist: c.artist, Album: c.album, Series: c.series, SeriesGuessed: c.guessed}
			}
			SetMetadataExtractor(newPerFileExtractorStub(t, tags))
			bm, err := AssembleBookMetadataWith(dir, filepath.Join(dir, "01.mp3"), 2, 0, c.ev)
			require.NoError(t, err)
			require.Equal(t, c.title, bm.Title)
			require.Equal(t, c.wantSeries, bm.SeriesName)
			require.Equal(t, c.position, bm.SeriesPosition)
		})
	}
}
