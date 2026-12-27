// file: internal/scanner/loose_pieces.go
// guid: e4508750-16ad-4dcc-bf0f-9f7be6859743

package scanner

import (
	"os"
	"slices"
	"sync"
)

// pieceGroup is the files of one folder that grouping left as a book each,
// although their names differ in nothing but a number. Whether they are pieces
// of one book or short whole books is decided from their lengths, and only when
// one of them would be imported: a folder of stored books costs no read.
type pieceGroup struct {
	files  []string
	once   sync.Once
	pieces bool
}

// minLoosePieces is how many files must be named alike to be read as pieces.
const minLoosePieces = 3

// equalCutSlack is how far the lengths of pieces cut to one length differ. The
// last piece is what was left.
const equalCutSlack = 0.02

// markLoosePieces notes the groups on their books. Until 2026-12-26 "With a
// Tangled Skein-01.mp3" to "-40.mp3", whose lengths the tag reader could not
// tell, came in as forty books.
func markLoosePieces(books []Book) {
	if !groupingRuleOn(ruleLoosePieces) {
		return
	}
	type key struct{ dir, text string }
	groups := map[key][]int{}
	for i := range books {
		b := &books[i]
		if len(b.SegmentFiles) > 1 || b.directoryFiles != nil {
			continue
		}
		n := partNameOf(b.FilePath)
		if len(n.numbers) > 0 {
			k := key{n.dir, n.text}
			groups[k] = append(groups[k], i)
		}
	}
	for _, at := range groups {
		if len(at) < minLoosePieces {
			continue
		}
		g := &pieceGroup{}
		for _, i := range at {
			g.files = append(g.files, books[i].FilePath)
			books[i].looseIn = g
		}
	}
}

// arePieces reads the lengths, once per scan.
func (g *pieceGroup) arePieces(length func(path string) int) bool {
	g.once.Do(func() { g.pieces = readAsPieces(g.files, length) })
	return g.pieces
}

// pieceLength is the length the grouping rules read, or, for a file their reader
// cannot tell, the slower probe's.
func pieceLength(path string) int {
	if sec := chapterFileDurationSec(path); sec > 0 {
		return sec
	}
	return diskArrivalProbe(nil).length(path)
}

// readAsPieces reports that files, named alike but for a number, are pieces of
// one book. Files of more than two hours are books of a series. Below that,
// names that count to a total ("3 of 8") say it, as do files too short to be a
// book and files cut to one length. Anything else may be short whole books.
func readAsPieces(files []string, length func(path string) int) bool {
	lengths := make([]int, len(files))
	short := 0
	for i, f := range files {
		lengths[i] = length(f)
		switch {
		case lengths[i] > bookLengthSec:
			return false
		case lengths[i] <= 0:
			fi, err := os.Stat(f)
			if err != nil || fi.Size() >= wholeBookMinBytes {
				return false // nothing is known about it
			}
			short++
		case lengths[i] < arrivalWholeFileSec:
			short++
		}
	}
	if short == len(files) || countToTotal(files) {
		return true
	}
	slices.Sort(lengths)
	most := lengths[len(lengths)-1]
	return lengths[0] > 0 && float64(most-lengths[1]) <= equalCutSlack*float64(most)
}

// countToTotal reports that one number in the names is the same in all files,
// and no other number of any of them is above it: "2 of 8", "02 - 09".
func countToTotal(files []string) bool {
	first := partNameOf(files[0]).numbers
	for at := 1; at < len(first); at++ {
		total := first[at]
		seen := map[int]bool{}
		if total >= len(files) && !slices.ContainsFunc(files, func(f string) bool {
			n := partNameOf(f).numbers
			if len(n) != len(first) || n[at] != total || n[at-1] < 1 || n[at-1] > total || seen[n[at-1]] {
				return true
			}
			seen[n[at-1]] = true
			return false
		}) {
			return true
		}
	}
	return false
}
