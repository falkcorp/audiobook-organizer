// file: internal/chaptershape/folderrule/folderrule.go
// version: 1.0.0
// guid: 2f6b9d84-3c1e-4a57-8e0b-91d7c45a6e23
// last-edited: 2026-12-03

// Package folderrule is the one decision "these files are the chapters of one
// book" for a folder whose files each carry a title of their own:
//
//	01 - The Bat Signal.mp3
//	02 - Crime Alley.mp3
//	03 - Ace Chemicals.mp3
//
// No chapter key groups such a folder (every stem names a different chapter),
// so the decision rests on the numbering, the album tags and the durations.
// The scanner's grouping rule (internal/scanner, chapter_folder_rules.go) and
// the fragment-consolidation repair (internal/plugins/maintenance) both ask
// this package, so the library is split and healed by one rule that cannot
// drift between the two.
//
// The package is pure: it reads no file, tag, playlist or store, and logs
// nothing. Callers supply what they know (file names, how many files carry the
// folder's album tag, whether a playlist claims the folder, and a way to read
// durations) and act on the verdict.
//
// It is a sub-package of internal/chaptershape and not that package because of
// an import cycle: it needs the numbering parser in internal/metadata, and
// internal/metadata reaches internal/chaptershape through internal/books/store
// (a layer-2 package that uses the one-chapter-per-folder rule there). It sits
// in layer 3 beside the scanner and below the plugins.
package folderrule

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

const (
	// MinFiles is the fewest files a folder may hold and still be read as
	// one book's chapters. Fewer cannot be told from two or three short works.
	MinFiles = 3

	// MaxFiles is the most files one folder-book may hold. It is the scanner's
	// maxDirectoryBookFiles ceiling (a scanner test pins the two together);
	// there is one number and this is its definition for the rule.
	MaxFiles = 250

	// MaxMedianSec is the longest median file a folder of chapter-titled files
	// may have and still be read as one book's chapters. A chapter rarely runs
	// past an hour; a folder of whole books numbered "01 - <title>" ...
	// "06 - <title>" runs for hours per file.
	MaxMedianSec = 3600
)

// Guard names one of the checks bounding the rule. A caller can switch guards
// off (Folder.Off) so a test can prove which verdicts depend on which check (a
// mutant check). Production passes zero: every guard on.
type Guard uint8

const (
	// GuardAlbumCoverage: when the folder has an album tag, at least half its
	// files must carry it.
	GuardAlbumCoverage Guard = 1 << iota
	// GuardContiguity: the numbering must run from 0 or 1 without a gap.
	GuardContiguity
	// GuardMedian: the median readable file must be chapter-sized.
	GuardMedian
)

// Folder is what the rule needs to know about one folder.
type Folder struct {
	// Names are the folder's audio file names, base name with extension, in
	// any order. Verdict.Order indexes into them.
	Names []string

	// AlbumTagged is how many of the files carry the folder's one album tag
	// (0 for a wholly untagged folder). When it is above 0, at least half of
	// the files must carry it: six separate 45-minute works numbered "01
	// <title>" ... "06 <title>" with one of them tagged are six works, not one
	// book. A partial download leaves the readable tags in the majority.
	AlbumTagged int

	// AlbumKinds is how many different album tags the folder's files carry.
	// More than one means separate books. 0 and 1 both pass.
	AlbumKinds int

	// Playlist is true when a playlist (cue, m3u) claims the folder's files. A
	// playlist is explicit evidence of another grouping and wins.
	Playlist bool

	// Off switches guards off. Zero is production.
	Off Guard
}

// Verdict is the rule's answer.
type Verdict struct {
	// OK is true when the folder is one book's chapters. Nothing else is
	// meaningful when it is false except Why.
	OK bool

	// Why names the first test that failed (empty when OK).
	Why string

	// Order lists indexes into Folder.Names in chapter order: disc first, then
	// every stripped number front to back (metadata.ChapterPos.Compare).
	Order []int

	// DiscTrackPairs is true when every file opened with a disc-track pair
	// ("01-03 <chapter title>").
	DiscTrackPairs bool

	// MedianSec is the median readable duration the verdict rested on.
	MedianSec int
}

// Durations reads the folder's file durations in seconds, one per Folder.Names
// entry, in the same order. 0 or less means unreadable. It is called at most
// once, and only after the numbering test has passed, because reading
// durations is the expensive step (a probe per file). A non-nil error (the
// caller was canceled) refuses the folder.
type Durations func() ([]int, error)

// Known is a Durations over durations a caller already holds, such as the
// ones stored on book_file rows.
func Known(durSec []int) Durations {
	return func() ([]int, error) { return durSec, nil }
}

// FolderChapterBook is the whole-folder rule for chapter-titled files. Every
// audio file of the folder opens with a leading index ("07 <chapter title>")
// or every one with a disc-track pair ("01-03 <chapter title>"), the indices
// run contiguously from 0 or 1 (per disc, and the discs too), and the folder
// holds MinFiles to MaxFiles files, its album tags agree and cover at least
// half the files, and no playlist claims it. Then, and only then, durations
// are read: at least one must be readable and the median readable file must be
// chapter-sized (MaxMedianSec).
//
// OK is false, with Why, when any test fails; nothing is claimed then and the
// caller's ordinary grouping runs. The error is the Durations error.
func FolderChapterBook(f Folder, durations Durations) (Verdict, error) {
	v := Number(f)
	if !v.OK {
		return v, nil
	}
	durs, err := durations()
	if err != nil {
		return Verdict{Why: "durations unavailable: " + err.Error()}, err
	}
	if len(durs) != len(f.Names) {
		return Verdict{Why: fmt.Sprintf("%d durations for %d files", len(durs), len(f.Names))},
			fmt.Errorf("folderrule: %d durations for %d files", len(durs), len(f.Names))
	}
	median, why := ChapterSized(durs, f.Off)
	if why != "" {
		return Verdict{Why: why}, nil
	}
	v.MedianSec = median
	return v, nil
}

// Number is the rule's first half: everything decidable from the names and
// the caller's tag and playlist facts, with no duration. A verdict that is OK
// here still has to pass ChapterSized (FolderChapterBook runs both).
func Number(f Folder) Verdict {
	n := len(f.Names)
	switch {
	case n < MinFiles:
		return Verdict{Why: fmt.Sprintf("%d files: fewer than %d", n, MinFiles)}
	case n > MaxFiles:
		return Verdict{Why: fmt.Sprintf("%d files: more than %d", n, MaxFiles)}
	case f.Playlist:
		return Verdict{Why: "a playlist claims the folder"}
	case f.AlbumKinds > 1:
		return Verdict{Why: fmt.Sprintf("%d different album tags: separate books", f.AlbumKinds)}
	case f.AlbumTagged > 0 && f.AlbumTagged*2 < n && f.Off&GuardAlbumCoverage == 0:
		return Verdict{Why: fmt.Sprintf("the album tag covers %d of %d files: under half", f.AlbumTagged, n)}
	}
	contiguous := func(nums []int) bool {
		return ContiguousFromStart(nums) || f.Off&GuardContiguity != 0
	}
	pos := make([]metadata.ChapterPos, n)
	pairs := 0
	for i, name := range f.Names {
		stem := strings.TrimSuffix(name, filepath.Ext(name))
		p, ok := metadata.ChapterPositionNested(stem)
		if !ok || len(p.Parts) == 0 || !metadata.HasLeadingChapterNumber(stem) {
			return Verdict{Why: fmt.Sprintf("%q does not open with a chapter number", name)}
		}
		if p.LeadPair {
			pairs++
		}
		pos[i] = p
	}
	switch pairs {
	case 0:
		lead := make([]int, n)
		for i, p := range pos {
			lead[i] = p.Parts[0]
		}
		if !contiguous(lead) {
			return Verdict{Why: "the numbers do not run from 0 or 1 without a gap"}
		}
	case n:
		tracks := map[int][]int{}
		for _, p := range pos {
			tracks[p.Parts[0]] = append(tracks[p.Parts[0]], p.Parts[1])
		}
		discs := make([]int, 0, len(tracks))
		for d := range tracks {
			discs = append(discs, d)
		}
		slices.Sort(discs) // the verdict names the lowest bad disc, the same on every run
		for _, d := range discs {
			if !contiguous(tracks[d]) {
				return Verdict{Why: fmt.Sprintf("the tracks of disc %d do not run from 0 or 1 without a gap", d)}
			}
		}
		if !contiguous(discs) {
			return Verdict{Why: "the discs do not run from 0 or 1 without a gap"}
		}
	default:
		// A mix of pairs and single indices is no one numbering.
		return Verdict{Why: "some files carry disc-track pairs and some single numbers"}
	}

	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		if c := pos[a].Compare(pos[b]); c != 0 {
			return c
		}
		return util.CompareNatural(f.Names[a], f.Names[b])
	})
	return Verdict{OK: true, Order: order, DiscTrackPairs: pairs > 0}
}

// ChapterSized is the rule's second half: at least one duration is readable
// and the median readable file is no longer than MaxMedianSec (unless
// GuardMedian is off in off). It returns the median, and a non-empty why when
// the folder fails.
func ChapterSized(durSec []int, off Guard) (median int, why string) {
	var known []int
	for _, d := range durSec {
		if d > 0 {
			known = append(known, d)
		}
	}
	if len(known) == 0 {
		return 0, "no file has a readable duration"
	}
	slices.Sort(known)
	median = known[len(known)/2]
	if len(known)%2 == 0 {
		median = (known[len(known)/2-1] + known[len(known)/2]) / 2
	}
	if median > MaxMedianSec && off&GuardMedian == 0 {
		return median, fmt.Sprintf("the median file runs %d s: longer than %d s, so whole books and not chapters", median, MaxMedianSec)
	}
	return median, ""
}

// ContiguousFromStart reports whether nums, taken as a set, are distinct and
// run from 0 or 1 with no gap. Starting at 0 or 1 is what keeps a shelf of
// years ("1997 - ...", "1998 - ...") from reading as a numbered set.
func ContiguousFromStart(nums []int) bool {
	if len(nums) == 0 {
		return false
	}
	s := slices.Clone(nums)
	slices.Sort(s)
	if s[0] != 0 && s[0] != 1 {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] != s[i-1]+1 {
			return false
		}
	}
	return true
}
