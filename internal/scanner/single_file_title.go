// file: internal/scanner/single_file_title.go
// guid: a4956f84-4d5a-48eb-a03c-60dee872c832

package scanner

import (
	"path/filepath"

	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// singleFileTitle is the title a single-file book takes from its tags, or ""
// when the tag holds none and the path must say.
//
// A title tag that is only a narrator credit ("read by Scott Brick") gives the
// narrator, not a title. One that is only a place in a set ("CD 2") is replaced
// by the album's name when the file is alone in its folder. Beside other files
// it is kept: without their numbers the loose pieces of one book would all
// carry one title and be linked as versions of each other.
func singleFileTitle(meta *metadata.Metadata, path string, exts []string) string {
	title := meta.Title
	if rest, narrator, ok := metadata.SplitNarratorCredit(title); ok {
		if meta.Narrator == "" {
			meta.Narrator = narrator
		}
		title = rest
	}
	if metadata.IsChapterOnlyTitle(title) && countAudioFilesInDir(filepath.Dir(path), exts) == 1 {
		return discAlbum(meta.Album)
	}
	return title
}

// singleFileSeries gives a single-file book the series and number its tags
// name. Without a series tag the album or title was taken for one: that guess
// is dropped when it is only the book's own name, and a numbered folder of a
// series ("<author>/<series>/24 - <title>") says better. It must run after the
// book's title and author are set.
//
// It reports that the tags named no series, so that whatever a later step reads
// off the title or path fills only a new book (holdGuessedSeries).
func singleFileSeries(b *Book, meta *metadata.Metadata, path string, exts []string) (guessed bool) {
	series, position := meta.Series, meta.SeriesIndex
	if meta.SeriesGuessed {
		dir := filepath.Dir(path)
		folder, ok := metadata.ReadNumberedFolder(dir, []string{b.Author})
		if ok && countAudioFilesInDir(dir, exts) == 1 {
			if folder.NumbersAlbumTitle(meta, b.Title) {
				b.Title, b.folderParse.Title = folder.Title, folder.Title
			}
			series, position = folder.Series, folder.Position
			b.folderParse.Series = series
		} else {
			series, position = meta.SeriesApartFrom(b.Title)
			guessed = series == ""
		}
	}
	if series != "" {
		b.Series = series
	}
	if position > 0 {
		b.Position = position
	}
	b.albumTag, b.positionTagged = meta.Album, meta.SeriesIndexTagged && position == meta.SeriesIndex
	return guessed
}

// holdGuessedSeries marks a series read off the title or path in place of a
// dropped guess as the folder parse's: a book already in the library keeps the
// series it has.
func holdGuessedSeries(b *Book) {
	if b.Series != "" && b.folderParse.Series == "" {
		b.folderParse.Series = b.Series
	}
}
