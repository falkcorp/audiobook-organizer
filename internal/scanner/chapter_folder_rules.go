// file: internal/scanner/chapter_folder_rules.go
// version: 1.0.0
// guid: fc793789-1642-40a2-acc1-82b4c76a007f
// last-edited: 2026-12-02

package scanner

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/chaptershape/folderrule"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

func stemOf(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

// folderChapterBook is the scanner's call to the whole-folder rule for
// chapter-titled files. The rule itself (numbering, album coverage, the
// median guard) lives in internal/chaptershape/folderrule, where the
// fragment-consolidation repair asks the same question; this function only
// supplies the scanner's facts and acts on the verdict.
//
// The scanner reads durations from disk, and only when the numbering has
// passed (folderrule.Durations is lazy: a probe per file is the expensive
// step). The caller has already refused folders a playlist groups and folders
// whose album tags disagree; albumKinds and playlist are passed anyway so the
// rule never depends on that. tagged is how many files carry the folder's
// one album tag (0 for a wholly untagged folder).
//
// ok is false when any test fails or ctx is canceled; nothing is claimed then
// and the ordinary grouping runs.
func folderChapterBook(ctx context.Context, files []string, tagged, albumKinds int, playlist bool) (Book, bool) {
	if !groupingRuleOn(ruleFolderChapters) {
		return Book{}, false
	}
	folder := folderrule.Folder{
		Names:       make([]string, len(files)),
		AlbumTagged: tagged,
		AlbumKinds:  albumKinds,
		Playlist:    playlist,
	}
	for i, f := range files {
		folder.Names[i] = filepath.Base(f)
	}
	if !groupingRuleOn(ruleFolderMedianGuard) {
		folder.Off |= folderrule.GuardMedian
	}
	if !groupingRuleOn(ruleFolderContiguityGuard) {
		folder.Off |= folderrule.GuardContiguity
	}
	if !groupingRuleOn(ruleFolderAlbumCoverage) {
		folder.Off |= folderrule.GuardAlbumCoverage
	}
	v, err := folderrule.FolderChapterBook(folder, func() ([]int, error) {
		return readGroupDurations(ctx, files)
	})
	if err != nil || !v.OK {
		return Book{}, false
	}
	segs := make([]string, len(v.Order))
	for i, idx := range v.Order {
		segs[i] = files[idx]
	}
	logger.InfoCtx(ctx, "scanner folder of chapter-titled files grouped as one book",
		"dir", filepath.Dir(files[0]), "count", len(files), "median_sec", v.MedianSec, "disc_track_pairs", v.DiscTrackPairs)
	return Book{
		FilePath:     files[0],
		Format:       strings.ToLower(filepath.Ext(files[0])),
		SegmentFiles: segs,
	}, true
}

// foldUntaggedIntoAlbum moves untagged files into the folder's one album
// group when they are the rest of the same book, and returns the grown group
// and the untagged files left over, in their arrival order. albumFiles[0]
// stays first: it is the book's lookup key on the next scan.
//
// A matching chapter key is a reason to look, not proof. For each non-empty
// key a tagged member carries, the joined set -- the tagged files with that
// key plus the untagged ones -- must itself prove one book, by the same
// evidence consolidateChapterGroups demands: three or more files that are a
// contiguous part/disc set (partOrDiscSet) or whose durations are chapters
// (chapterEvidence: mostly short, none book-length). An author shelf of whole
// books, one of them tagged, shares a key and is still whole books. The
// empty key never folds: "01" and "Chapter 1" both reduce to it, and two
// numbered runs in one folder are not thereby one book. Nothing folds past
// maxDirectoryBookFiles. thresholdSec is chapterThresholdMin in seconds,
// passed in so the scanner reads the setting in one place.
//
// A folded file that is new on disk joins the album book's row on the next
// scan (checkFileOwnership's staged arrival), which is why the evidence must
// hold before anything is folded.
func foldUntaggedIntoAlbum(ctx context.Context, albumFiles, untagged []string, thresholdSec int) (grown, rest []string, err error) {
	if len(albumFiles) >= maxDirectoryBookFiles {
		return albumFiles, untagged, nil
	}
	foldable := func(key string, kind chapterKeyKind) bool {
		return kind != chapterKeyNone && (key != "" || !groupingRuleOn(ruleFoldNonEmptyKey))
	}
	taggedByKey := map[string][]string{}
	for _, f := range albumFiles {
		if key, kind := chapterGroupKey(stemOf(f)); foldable(key, kind) {
			taggedByKey[key] = append(taggedByKey[key], f)
		}
	}
	joiners := map[string][]string{}
	var keys []string
	for _, f := range untagged {
		key, kind := chapterGroupKey(stemOf(f))
		if !foldable(key, kind) || taggedByKey[key] == nil {
			continue
		}
		if joiners[key] == nil {
			keys = append(keys, key)
		}
		joiners[key] = append(joiners[key], f)
	}
	if len(keys) == 0 {
		return albumFiles, untagged, nil
	}

	joins := map[string]bool{}
	size := len(albumFiles)
	for _, key := range keys {
		joined := append(slices.Clone(taggedByKey[key]), joiners[key]...)
		if size+len(joiners[key]) > maxDirectoryBookFiles {
			continue
		}
		if groupingRuleOn(ruleFoldEvidence) {
			if len(joined) < 3 {
				continue
			}
			if !(groupingRuleOn(rulePartDiscSet) && partOrDiscSet(joined)) {
				durations, derr := readGroupDurations(ctx, joined)
				if derr != nil {
					return nil, nil, derr
				}
				if !chapterEvidence(durations, thresholdSec) {
					continue
				}
			}
		}
		size += len(joiners[key])
		for _, f := range joiners[key] {
			joins[f] = true
		}
	}
	grown = albumFiles
	for _, f := range untagged {
		if joins[f] {
			grown = append(grown, f)
		} else {
			rest = append(rest, f)
		}
	}
	return grown, rest, nil
}

// orderByChapterPosition re-sorts segs by the position each stem carries
// (metadata.ChapterPositionNested: disc first, then every stripped number front to
// back) when every stem has one and no two are equal; otherwise segs is left
// as it came. "Part 1, Chapter 03" then sorts inside Part 1 rather than among
// the other parts' third chapters.
func orderByChapterPosition(segs []string) {
	if !groupingRuleOn(ruleChapterPositionOrder) {
		return
	}
	pos := make(map[string]metadata.ChapterPos, len(segs))
	for _, s := range segs {
		p, ok := metadata.ChapterPositionNested(stemOf(s))
		if !ok {
			return
		}
		pos[s] = p
	}
	sorted := slices.Clone(segs)
	slices.SortStableFunc(sorted, func(a, b string) int { return pos[a].Compare(pos[b]) })
	for i := 1; i < len(sorted); i++ {
		if pos[sorted[i-1]].Compare(pos[sorted[i]]) == 0 {
			return
		}
	}
	copy(segs, sorted)
}
