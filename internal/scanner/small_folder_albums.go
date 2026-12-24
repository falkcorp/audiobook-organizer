// file: internal/scanner/small_folder_albums.go
// guid: 369b5b0d-8901-4cef-b5d6-45a7e48db305

package scanner

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/chaptershape/folderrule"
	"github.com/falkcorp/audiobook-organizer/internal/trackseq"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// albumAside is a bracketed remark in an album tag: "(Unabridged)", "[Disc 2]".
var albumAside = regexp.MustCompile(`\s*[(\[][^()\[\]]*[)\]]`)

// albumWork is what an album tag names once remarks and a trailing part, disc or
// chapter number are gone, so spellings of one book compare equal.
func albumWork(album string) string {
	if bare := strings.TrimSpace(albumAside.ReplaceAllString(album, "")); bare != "" {
		album = bare
	}
	if key, kind := chapterGroupKey(album); kind != chapterKeyNone && key != "" {
		return key
	}
	return util.NormalizeString(album)
}

// smallFolderHoldsAnotherBook reports whether a small folder whose first files
// agree on one album also holds a different book. albums is each file's album tag,
// "" when it has none.
//
// The first files make the folder one book unless there is evidence against it,
// and an odd album tag alone is none: a bonus chapter, an epilogue or one badly
// tagged file belongs to the book. It takes files of another album that are a
// book of their own, two or more of them, or one as long as a whole book. When
// the file names number the whole folder in one unbroken run, it is one book
// whatever the tags say.
func smallFolderHoldsAnotherBook(ctx context.Context, files, albums []string) (bool, error) {
	work := albumWork(albums[0])
	others := map[string][]string{}
	for i, f := range files {
		if albums[i] == "" {
			continue
		}
		if w := albumWork(albums[i]); w != work {
			others[w] = append(others[w], f)
		}
	}
	if len(others) == 0 {
		return false, nil
	}
	nums := make([]int, 0, len(files))
	for _, f := range files {
		if n, _, ok := trackseq.Extract(strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))); ok {
			nums = append(nums, n)
		}
	}
	if len(nums) == len(files) && folderrule.ContiguousFromStart(nums) {
		return false, nil
	}
	var single []string
	for _, group := range others {
		if len(group) > 1 {
			return true, nil
		}
		single = append(single, group...)
	}
	durations, err := readGroupDurations(ctx, single)
	if err != nil {
		return false, err
	}
	return slices.Max(durations) >= chapterThresholdMin()*60, nil
}
