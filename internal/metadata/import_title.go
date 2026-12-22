// file: internal/metadata/import_title.go
// guid: 8bfa979a-6aa6-44cc-aa40-ed22c414e71b

package metadata

import (
	"path/filepath"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// importWholeBookMinSeconds is the runtime under which a single file with a
// numbered title is taken for one chapter of a book. It matches the junk-title
// fixer's own gate (junkMinDurationSeconds).
const importWholeBookMinSeconds = 30 * 60

// ImportedTitle is the title to store for a newly read book: title without a
// track number or junk punctuation in front of it ("03 - Gridlinked" gives
// "Gridlinked"), as StripJunkTitlePrefix decides it. Titles that begin with a
// number of their own ("1984", "11/22/63", "96 Hours") come back unchanged.
//
// file is the audio file of a single-file book, "" for a book of several files
// or a folder. A single file that looks like one chapter keeps its number: it
// runs under 30 minutes (durationSec, 0 when unknown), or its folder holds
// another file named the same but for its digits. Without their numbers the
// chapters of one book would all carry the same title, and the scanner links
// same-titled files of a folder as versions of one another.
func ImportedTitle(title, file string, durationSec int, exts []string) string {
	stripped, ok := StripJunkTitlePrefix(title)
	if !ok || (file != "" && looksLikeOneChapter(file, durationSec, exts)) {
		return title
	}
	return stripped
}

func looksLikeOneChapter(file string, durationSec int, exts []string) bool {
	if durationSec > 0 && durationSec < importWholeBookMinSeconds {
		return true
	}
	own := digitlessStem(file)
	for _, other := range listAudioFiles(filepath.Dir(file), exts) {
		if filepath.Base(other) != filepath.Base(file) && digitlessStem(other) == own {
			return true
		}
	}
	return false
}

// digitlessStem is a file's name without extension, digits, spaces and
// punctuation: equal for "01 - Eldest.mp3" and "02 - Eldest.mp3".
func digitlessStem(file string) string {
	base := filepath.Base(file)
	return util.NormalizeString(strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || strings.ContainsRune(" -_.,()[]#", r) {
			return -1
		}
		return r
	}, strings.TrimSuffix(base, filepath.Ext(base))))
}

// SameTitleButForPrefix reports whether two different titles are the same one
// with and without a track number in front ("03 - Gridlinked", "Gridlinked"),
// or with two different ones.
func SameTitleButForPrefix(a, b string) bool {
	bare := func(t string) (string, bool) {
		if s, ok := StripJunkTitlePrefix(t); ok {
			return s, true
		}
		return strings.TrimSpace(t), false
	}
	bareA, prefixedA := bare(a)
	bareB, prefixedB := bare(b)
	return (prefixedA || prefixedB) && strings.EqualFold(bareA, bareB)
}
