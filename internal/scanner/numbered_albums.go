// file: internal/scanner/numbered_albums.go
// guid: 9715a1b0-d6d1-46bd-9b4e-30ea0125e330

package scanner

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/chaptershape/folderrule"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// numberedAlbumBook is a folder whose every file is tagged and whose album tags
// differ only in their numbering: "Chapter 1", "Chapter 2", or "Dune Part 1",
// "Dune Part 2". Some rips write each file's own title into its album, and
// until 2026-12-24 the differing albums made every chapter a book.
//
// The albums must share one chapter key. Then either they are the parts or
// discs of one book, numbered from 0 or 1 without a gap, whatever their length;
// or there are three or more files, each with an album of its own, that prove
// chapters by duration (chapterEvidence), so a shelf of whole novels tagged
// "Batman 1", "Batman 2" stays a shelf.
func numberedAlbumBook(ctx context.Context, files []string, albumOf map[string]string) (Book, bool) {
	if !groupingRuleOn(ruleNumberedAlbums) || len(files) < 2 || len(files) > maxDirectoryBookFiles {
		return Book{}, false
	}
	sharedKey := ""
	pos := make(map[string]metadata.ChapterPos)
	var nums []int
	parts := true
	for i, f := range files {
		// Another format is another copy, not the next part.
		if !strings.EqualFold(filepath.Ext(f), filepath.Ext(files[0])) {
			return Book{}, false
		}
		album := strings.TrimSpace(albumOf[f])
		key, kind := chapterGroupKey(album)
		if kind == chapterKeyNone || (i > 0 && key != sharedKey) {
			return Book{}, false
		}
		sharedKey = key
		if _, seen := pos[album]; seen {
			continue
		}
		p, ok := metadata.ChapterPositionNested(album)
		if !ok {
			return Book{}, false
		}
		for _, other := range pos {
			if other.Compare(p) == 0 {
				return Book{}, false
			}
		}
		pos[album] = p
		n, isPart := metadata.ChapterPartOrDiscNumber(album)
		parts = parts && isPart
		nums = append(nums, n)
	}
	if !parts || !folderrule.ContiguousFromStart(nums) {
		if len(files) < 3 || len(pos) != len(files) {
			return Book{}, false
		}
		durations, err := readGroupDurations(ctx, files)
		if err != nil || !chapterEvidence(durations, chapterThresholdMin()*60) {
			return Book{}, false
		}
	}
	segs := slices.Clone(files)
	slices.SortFunc(segs, func(a, b string) int {
		if c := pos[strings.TrimSpace(albumOf[a])].Compare(pos[strings.TrimSpace(albumOf[b])]); c != 0 {
			return c
		}
		return util.CompareNatural(a, b)
	})
	return Book{FilePath: files[0], Format: strings.ToLower(filepath.Ext(files[0])), SegmentFiles: segs}, true
}
