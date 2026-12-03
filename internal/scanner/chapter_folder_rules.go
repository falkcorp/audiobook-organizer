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

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// folderChapterMaxMedianSec is the longest median file a folder of
// chapter-titled files may have and still be read as one book's chapters. A
// chapter rarely runs past an hour; a folder of whole books numbered "01 -
// <title>" … "06 - <title>" runs for hours per file.
const folderChapterMaxMedianSec = 3600

func stemOf(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

// folderChapterBook is the whole-folder rule for chapter-titled files: every
// audio file of the folder opens with a leading index ("07 <chapter title>")
// or every one with a disc-track pair ("01-03 <chapter title>"), the indices
// run contiguously from 0 or 1 (per disc, and the discs too), and the folder
// holds 3 to maxDirectoryBookFiles files. Then, and only then, durations are
// read: the median readable file must be chapter-sized
// (folderChapterMaxMedianSec), and at least one must be readable.
//
// The caller has already refused folders whose album tags disagree and
// folders a playlist groups. ok is false when any test fails or ctx is
// canceled; nothing is claimed then and the ordinary grouping runs.
func folderChapterBook(ctx context.Context, files []string) (Book, bool) {
	if !groupingRuleOn(ruleFolderChapters) || len(files) < 3 || len(files) > maxDirectoryBookFiles {
		return Book{}, false
	}
	type posFile struct {
		path string
		pos  metadata.ChapterPos
	}
	items := make([]posFile, len(files))
	pairs := 0
	for i, f := range files {
		stem := stemOf(f)
		pos, ok := metadata.ChapterPositionNested(stem)
		if !ok || len(pos.Parts) == 0 || !metadata.HasLeadingChapterNumber(stem) {
			return Book{}, false
		}
		if pos.LeadPair {
			pairs++
		}
		items[i] = posFile{path: f, pos: pos}
	}
	switch pairs {
	case 0:
		lead := make([]int, len(items))
		for i, it := range items {
			lead[i] = it.pos.Parts[0]
		}
		if !contiguousFromStart(lead) {
			return Book{}, false
		}
	case len(items):
		tracks := map[int][]int{}
		for _, it := range items {
			tracks[it.pos.Parts[0]] = append(tracks[it.pos.Parts[0]], it.pos.Parts[1])
		}
		discs := make([]int, 0, len(tracks))
		for d, ts := range tracks {
			if !contiguousFromStart(ts) {
				return Book{}, false
			}
			discs = append(discs, d)
		}
		if !contiguousFromStart(discs) {
			return Book{}, false
		}
	default:
		return Book{}, false // a mix of pairs and single indices is no one numbering
	}

	durations, err := readGroupDurations(ctx, files)
	if err != nil {
		return Book{}, false
	}
	var known []int
	for _, d := range durations {
		if d > 0 {
			known = append(known, d)
		}
	}
	if len(known) == 0 {
		return Book{}, false
	}
	slices.Sort(known)
	median := known[len(known)/2]
	if len(known)%2 == 0 {
		median = (known[len(known)/2-1] + known[len(known)/2]) / 2
	}
	if median > folderChapterMaxMedianSec {
		return Book{}, false
	}

	slices.SortStableFunc(items, func(a, b posFile) int {
		if c := a.pos.Compare(b.pos); c != 0 {
			return c
		}
		return util.CompareNatural(a.path, b.path)
	})
	segs := make([]string, len(items))
	for i, it := range items {
		segs[i] = it.path
	}
	logger.InfoCtx(ctx, "scanner folder of chapter-titled files grouped as one book",
		"dir", filepath.Dir(files[0]), "count", len(files), "median_sec", median, "disc_track_pairs", pairs > 0)
	return Book{
		FilePath:     files[0],
		Format:       strings.ToLower(filepath.Ext(files[0])),
		SegmentFiles: segs,
	}, true
}

// foldUntaggedIntoAlbum moves every untagged file whose chapter key one of
// albumFiles carries into the album group, and returns the grown group and
// the untagged files left over. albumFiles[0] stays first: it is the book's
// lookup key on the next scan.
func foldUntaggedIntoAlbum(albumFiles, untagged []string) (grown, rest []string) {
	keys := make(map[string]bool, len(albumFiles))
	for _, f := range albumFiles {
		if key, kind := chapterGroupKey(stemOf(f)); kind != chapterKeyNone {
			keys[key] = true
		}
	}
	if len(keys) == 0 {
		return albumFiles, untagged
	}
	grown = albumFiles
	for _, f := range untagged {
		if key, kind := chapterGroupKey(stemOf(f)); kind != chapterKeyNone && keys[key] {
			grown = append(grown, f)
		} else {
			rest = append(rest, f)
		}
	}
	return grown, rest
}

// orderByChapterPosition re-sorts segs by the position each stem carries
// (metadata.ChapterPositionNested: disc first, then every stripped number front to
// back) when every stem has one and no two are equal; otherwise segs is left
// as it came. "Part 1, Chapter 03" then sorts inside Part 1 rather than among
// the other parts' third chapters.
func orderByChapterPosition(segs []string) {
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
