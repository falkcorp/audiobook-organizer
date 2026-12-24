// file: internal/regroup/missing_parts.go
// guid: 13fe0c76-683d-42af-b837-ed221afe6636

package regroup

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// titlePartRe reads the part out of a title like "Bear Head - 12".
var titlePartRe = regexp.MustCompile(`\pL.*\s-\s*(\d{1,4})$`)

// ownNumber is the part number a file carried before anything was renamed or
// renumbered, and how many parts it says there are (0 when it doesn't say).
func ownNumber(b ShatterBook) (part, total int, ok bool) {
	if part, total, ok := titleNumber(b); ok {
		return part, total, true
	}
	original := baseNoExt(b.OriginalName)
	if p, ok := numbered(original); ok {
		return p.part, p.total, true
	}
	n, ok := fileTrackNum(original)
	return n, 0, ok
}

// titleNumber is ownNumber from the titles and the file's own folder ("Bear Head - 12").
// They come first: in folders with one chapter each, every file can have had the same
// name.
func titleNumber(b ShatterBook) (part, total int, ok bool) {
	for _, name := range []string{b.TagTitle, b.Title} {
		if p, ok := numbered(name); ok {
			return p.part, p.total, true
		}
	}
	for _, name := range []string{b.TagTitle, b.Title, filepath.Base(filepath.Dir(b.FilePath))} {
		if m := titlePartRe.FindStringSubmatch(strings.TrimSpace(name)); m != nil {
			n, _ := strconv.Atoi(m[1])
			return n, 0, true
		}
	}
	return 0, 0, false
}

// missingParts reports how many parts of a book are not among its files, going by the
// files' own numbers. The track numbers on a card can't tell: they are dealt out 1..N
// over whatever is there.
//
// It answers only when the numbers clearly count parts (at least half the files carry
// one, and at least 80% of those differ) and leave more gaps than the files without a
// number could fill.
func missingParts(members []memberInfo) (missing, highest int, ok bool) {
	seen := map[int]bool{}
	count := 0
	for _, m := range members {
		n, total, has := ownNumber(m.book)
		if !has {
			continue
		}
		count++
		seen[n] = true
		highest = max(highest, n, total)
	}
	if count*2 < len(members) || len(seen)*5 < count*4 {
		return 0, 0, false
	}
	missing = gaps(seen, highest)
	if byDisc, isDisc := discGaps(seen); isDisc {
		missing = min(missing, byDisc)
	}
	return missing, highest, missing > len(members)-count
}

// gaps counts the numbers from 1 to highest that are not in seen.
func gaps(seen map[int]bool, highest int) int {
	have := 0
	for n := range seen {
		if n >= 1 {
			have++
		}
	}
	return highest - have
}

// discGaps reads numbers as disc and track (101, 102, … 201), and counts the tracks
// missing on each disc plus the discs with none.
func discGaps(seen map[int]bool) (missing int, ok bool) {
	discs := map[int]map[int]bool{}
	last := 0
	for n := range seen {
		disc, track := n/100, n%100
		if disc == 0 || track == 0 {
			return 0, false
		}
		if discs[disc] == nil {
			discs[disc] = map[int]bool{}
		}
		discs[disc][track] = true
		last = max(last, disc)
	}
	for disc := 1; disc <= last; disc++ {
		highest := 1 // a disc with nothing here misses at least one track
		for track := range discs[disc] {
			highest = max(highest, track)
		}
		missing += gaps(discs[disc], highest)
	}
	return missing, true
}

// estimatedTotalSec is the length of all the files together. A file whose length isn't
// known counts as an average one.
func estimatedTotalSec(ev RecommendationEvidence, members []memberInfo) int {
	total := 0
	for _, m := range members {
		total += max(m.book.DurationSec, 0)
	}
	if ev.DurationsKnown == 0 {
		return 0
	}
	return total * ev.Members / ev.DurationsKnown
}

// sameFileTwice finds files that are second copies although their names now differ: the
// same name before they were renamed, and the same length to the second. It returns the
// first file that has one, and how many files are second copies. Tracks of a disc set
// share names ("01.mp3" on each disc), and so do chapters with a folder each, so files
// of another disc or with another number in their title or folder are not copies. A name shared by many files of one length says nothing (maxAlike).
func sameFileTwice(members []memberInfo) (a ShatterBook, copies int) {
	type key struct {
		disc int
		part int // titleNumber, -1 when there is none
		name string
		sec  int
	}
	named := map[key][]ShatterBook{}
	var keys []key
	for _, m := range members {
		if m.book.OriginalName == "" || m.book.DurationSec <= 0 {
			continue
		}
		k := key{part: -1, name: strings.ToLower(m.book.OriginalName), sec: m.book.DurationSec}
		if part, _, ok := titleNumber(m.book); ok {
			k.part = part
		}
		if m.structure == "disc" {
			k.disc = m.num
		}
		if len(named[k]) == 0 {
			keys = append(keys, k)
		}
		named[k] = append(named[k], m.book)
	}
	for _, k := range keys {
		if same := named[k]; len(same) > 1 && len(same) <= maxAlike {
			if copies == 0 {
				a = same[0]
			}
			copies += len(same) - 1
		}
	}
	return a, copies
}
