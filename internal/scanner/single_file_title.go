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
