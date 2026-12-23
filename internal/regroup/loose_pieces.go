// file: internal/regroup/loose_pieces.go
// guid: e5820495-1dce-4edb-871c-ddea62250361

package regroup

import (
	"cmp"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A book cut into numbered pieces ("Cobra 062 of 151") and imported with one folder per
// piece never shares a folder, so grouping by folder sees each piece alone, or pairs
// the two copies of one piece: 92 cards for one book. loosePieces groups such a set by
// what its names say instead.

// minPieces is how many different numbers make a set. "Part 1 of 2" is two long parts,
// a shape the folder rules already read.
const minPieces = 5

var (
	// "Cobra 062 of 151"
	pieceOfRe = regexp.MustCompile(`(?i)^(.*\pL.*?)[\s_-]+(\d{1,3}) of (\d{1,3})(?:_copy\d*)?$`)
	// "Hyperion 002-149", "002-132 EV02 The Protectors War". Three digits each, so
	// that years and bitrates stay out.
	pieceDashRe = regexp.MustCompile(`^(.*\pL.*?)\s+(\d{3})-(\d{3})(?: \d|_copy\d*)?$`)
	dashPieceRe = regexp.MustCompile(`^(\d{3})-(\d{3})\s+(.*\pL.*?)(?: \d|_copy\d*)?$`)
	// "Elantris 002 of": the tag field was too short for the total.
	pieceCutRe = regexp.MustCompile(`(?i)^(.*\pL.*?)\s+(\d{3}) of?$`)
	// "The Second Foundation Cd3 Of 818": CD 3 of 8, piece 18 of the book.
	pieceCDRe = regexp.MustCompile(`(?i)^(.*\pL.*?)[\s_-]+cd\s?(\d) of (\d)(\d{2})$`)
)

type piece struct {
	name     string
	part     int
	total    int  // 0 when the name was cut off, or numbers discs
	discs    int  // "CdN Of M": M
	byFolder bool // the set stays inside one parent folder
}

// pieceOf reads the number out of a book's names. authors holds the letters of the
// authors' folders: a title that is one of them says nothing about the book, which the
// file's original name then may ("008-299 Kevin J Anderson - Horizon Storms.mp3").
func pieceOf(b ShatterBook, authors map[string]bool) (piece, bool) {
	if m := pieceCDRe.FindStringSubmatch(strings.TrimSpace(b.TagTitle)); m != nil {
		disc, n := atoi(m[2]), atoi(m[4])
		discs := atoi(m[3])
		if disc >= 1 && disc <= discs {
			return piece{name: m[1], part: disc*100 + n, discs: discs}, true
		}
	}
	for _, name := range []string{b.Title, filepath.Base(filepath.Dir(b.FilePath))} {
		p, ok := numbered(name)
		if !ok {
			continue
		}
		p.byFolder = true
		if authors[letters(p.name)] {
			o, ok := numbered(baseNoExt(b.OriginalName))
			if title, cut := strings.CutPrefix(o.name, p.name+" - "); ok && cut && o.part == p.part && o.total == p.total && !authors[letters(title)] {
				p.name, p.byFolder = title, false
			}
		}
		return p, true
	}
	return piece{}, false
}

func letters(s string) string { return strings.Join(letterRuns(s), "") }

// numbered reads "NAME 062 of 151" and its other forms.
func numbered(name string) (piece, bool) {
	name = strings.TrimSpace(name)
	var p piece
	if m := pieceOfRe.FindStringSubmatch(name); m != nil {
		p = piece{name: m[1], part: atoi(m[2]), total: atoi(m[3])}
	} else if m := pieceDashRe.FindStringSubmatch(name); m != nil {
		p = piece{name: m[1], part: atoi(m[2]), total: atoi(m[3])}
	} else if m := dashPieceRe.FindStringSubmatch(name); m != nil {
		p = piece{name: m[3], part: atoi(m[1]), total: atoi(m[2])}
	} else if m := pieceCutRe.FindStringSubmatch(name); m != nil {
		p = piece{name: m[1], part: atoi(m[2])}
	}
	return p, p.part >= 1 && (p.total == 0 || p.part <= p.total)
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

type numberedPiece struct {
	memberInfo
	piece
}

// loosePieces takes the sets of loose pieces out of kept and returns one group for each,
// with the members that are left. all is every book of the library, to look for a whole
// copy in.
func loosePieces(kept []memberInfo, all []ShatterBook) (groups []RegroupGroup, rest []memberInfo) {
	// The folder above a whole book's own is its author's, or now and then its series'.
	authors := map[string]bool{}
	for _, b := range all {
		if b.DurationSec >= bookLengthSec {
			authors[letters(filepath.Base(filepath.Dir(filepath.Dir(b.FilePath))))] = true
		}
	}
	var pieces []numberedPiece
	for _, m := range kept {
		p, ok := pieceOf(m.book, authors)
		if ok && !m.book.NoFile && m.book.DurationSec < bookLengthSec {
			pieces = append(pieces, numberedPiece{m, p})
		}
	}
	// Longest name first, so that a cut-off name finds the whole one.
	slices.SortStableFunc(pieces, func(a, b numberedPiece) int { return cmp.Compare(len(b.name), len(a.name)) })
	byKey := map[string][][]numberedPiece{}
	for _, p := range pieces {
		// Two authors can each have a "Furious Gulf", so the folder above the pieces
		// belongs to the key. The other names carry the author themselves.
		key := fmt.Sprintf("%v\x00%d\x00%d", numbersIn(workTitle(p.name)), p.total, p.discs)
		if p.byFolder {
			key += "\x00" + filepath.Dir(filepath.Dir(p.book.FilePath))
		}
		i := slices.IndexFunc(byKey[key], func(set []numberedPiece) bool {
			full, name := workWords(set[0].name), workWords(p.name)
			return slices.Equal(full, name) || (p.total > 0 && cutOff(name, full))
		})
		if i < 0 {
			byKey[key] = append(byKey[key], nil)
			i = len(byKey[key]) - 1
		}
		byKey[key][i] = append(byKey[key][i], p)
	}
	var sets [][]numberedPiece
	for _, s := range byKey {
		sets = append(sets, s...)
	}
	taken := map[string]bool{}
	for _, set := range sets {
		if !isPieceSet(set) {
			continue
		}
		for _, m := range set {
			taken[m.book.BookID] = true
		}
		groups = append(groups, pieceGroup(set, all))
	}
	for _, m := range kept {
		if !taken[m.book.BookID] {
			rest = append(rest, m)
		}
	}
	return groups, rest
}

// isPieceSet asks for enough different numbers in as many folders, and a known length
// for most: without one a piece may as well be a whole book.
func isPieceSet(set []numberedPiece) bool {
	nums, folders, known := map[int]bool{}, map[string]bool{}, 0
	for _, m := range set {
		nums[m.part] = true
		folders[m.parentDir] = true
		if m.book.DurationSec > 0 {
			known++
		}
	}
	return len(nums) >= minPieces && len(folders) >= minPieces && known*2 > len(set)
}

func pieceGroup(set []numberedPiece, all []ShatterBook) RegroupGroup {
	name := strings.TrimRight(set[0].name, " -_") // the longest one
	slices.SortFunc(set, func(a, b numberedPiece) int {
		return cmp.Or(cmp.Compare(a.part, b.part), cmp.Compare(a.book.BookID, b.book.BookID))
	})
	first := set[0]
	members := make([]memberInfo, 0, len(set))
	secs, distinct := 0, 0
	for i, m := range set {
		members = append(members, m.memberInfo)
		if i == 0 || m.part != set[i-1].part {
			distinct++
			secs += m.book.DurationSec
		}
	}
	parent := first.book.FilePath
	for _, m := range set {
		for parent != filepath.Dir(parent) && !strings.HasPrefix(m.book.FilePath, parent+string(filepath.Separator)) {
			parent = filepath.Dir(parent)
		}
	}
	label := name + " (loose pieces)"
	if first.total > 0 {
		label = fmt.Sprintf("%s (loose pieces of %d)", name, first.total)
	} else if first.discs > 0 {
		label = fmt.Sprintf("%s (loose pieces of %d CDs)", name, first.discs)
	}

	g := RegroupGroup{
		FolderRef:              filepath.Join(parent, strings.ReplaceAll(label, "/", "-")),
		Kind:                   KindAmbiguous,
		SurvivorTitle:          name,
		ProposedAction:         "review: one book imported as loose pieces",
		Structure:              "pieces",
		RecommendedAction:      ActionInsufficientEvidence,
		RecommendationEvidence: gatherEvidence(members, 1, len(set), "pieces"),
	}
	have := fmt.Sprintf("%d loose pieces of %q", len(set), name)
	if first.total > 0 {
		have += fmt.Sprintf(", %d of its %d parts", distinct, first.total)
	}
	have += fmt.Sprintf(" (%s)", humanRuntime(secs))
	if extra := len(set) - distinct; extra > 0 {
		have += fmt.Sprintf(", %d of them there twice", extra)
	}
	complete := first.total > 0 && distinct == first.total && len(set) == distinct
	whole, found := wholeCopy(first, name, secs, distinct, all)
	switch {
	case found:
		g.JoinRefused = fmt.Sprintf("the library seems to have the whole book already, in %s (%s)",
			filepath.Dir(whole.FilePath), humanRuntime(whole.DurationSec))
	case first.total == 0:
		g.JoinRefused = "the names do not say how many parts there are, so a gap would go unseen"
	case !complete:
		g.JoinRefused = "combining them would leave gaps or play parts twice"
	default:
		assignDiscTrack(members)
		g.Kind = KindMultidisc
		g.RecommendedAction = ActionCombine
		g.ProposedAction = "collapse loose pieces into 1 multi-file audiobook"
		g.RecommendationReason = have + ": every part is there once, and no whole copy was found"
	}
	if g.JoinRefused != "" {
		g.RecommendationReason = have + ": " + g.JoinRefused
	}
	for _, m := range members {
		g.Members = append(g.Members, m.book)
	}
	return g
}

// wholeCopy looks through the whole library for a book with the pieces' title that is at
// least four fifths as long as they are together, since editions differ. Imports file a copy under any author, and a
// copy that is missed offers a wrong combine, so another author's book of that name
// counts too. Of several it names the one closest to the length the whole set would
// have, then the pieces' own author's, then the listed one.
func wholeCopy(p numberedPiece, name string, secs, distinct int, all []ShatterBook) (ShatterBook, bool) {
	want, wantNum := workWords(name), numbersIn(workTitle(name))
	expect := secs
	if p.total > 0 {
		expect = secs / distinct * p.total
	}
	root := ""
	if p.byFolder {
		root = filepath.Dir(filepath.Dir(p.book.FilePath)) + string(filepath.Separator)
	}
	off := func(b ShatterBook) int { return max(b.DurationSec-expect, expect-b.DurationSec) }
	first := func(yes bool) int {
		if yes {
			return 0
		}
		return 1
	}
	var found []ShatterBook
	for _, b := range all {
		if b.NoFile || b.DurationSec < bookLengthSec || b.DurationSec < secs-secs/5 {
			continue
		}
		title := b.Title
		// "Hyperion 001-149" can also be the whole book under its first piece's name.
		if n, ok := numbered(title); ok && n.part == 1 && n.total == p.total {
			title = n.name
		}
		words := workWords(title)
		if (slices.Equal(words, want) || cutOff(want, words)) && sameVolume(numbersIn(workTitle(title)), wantNum) {
			found = append(found, b)
		}
	}
	if len(found) == 0 {
		return ShatterBook{}, false
	}
	return slices.MinFunc(found, func(a, b ShatterBook) int {
		return cmp.Or(
			cmp.Compare(first(p.total > 0 && off(a)*10 <= expect), first(p.total > 0 && off(b)*10 <= expect)),
			cmp.Compare(first(strings.HasPrefix(a.FilePath, root)), first(strings.HasPrefix(b.FilePath, root))),
			cmp.Compare(first(a.IsPrimary), first(b.IsPrimary)),
			cmp.Compare(off(a), off(b)),
			cmp.Compare(a.BookID, b.BookID))
	}), true
}

// cutOff reports whether name is full with the end of its last word missing, as a tag
// field that is too short leaves it: "A Meeting at Corval".
func cutOff(name, full []string) bool {
	n := len(name) - 1
	return n >= 0 && len(full) == n+1 && slices.Equal(name[:n], full[:n]) &&
		len(name[n]) >= 4 && strings.HasPrefix(full[n], name[n])
}

var (
	bracketRe    = regexp.MustCompile(`\([^)]*\)|\[[^\]]*\]`)
	spacedDashRe = regexp.MustCompile(`\s-|-\s`)
	seriesCodeRe = regexp.MustCompile(`^\s*[A-Z]{1,4}\d+\s+`)
)

// sameVolume compares the numbers in two titles. "Cobra 01" is the first book, which is
// often called just "Cobra".
func sameVolume(a, b map[int]bool) bool {
	first := map[int]bool{1: true}
	return maps.Equal(a, b) || (len(a) == 0 && maps.Equal(b, first)) || (len(b) == 0 && maps.Equal(a, first))
}

// workTitle is the part of a title that names the work: "EV02 The Protectors War" without
// its series code, "Isaac Asimov - Foundation - Book 03 - Second Foundation" from the last
// dash on.
func workTitle(title string) string {
	t := seriesCodeRe.ReplaceAllString(bracketRe.ReplaceAllString(title, " "), "")
	if cuts := spacedDashRe.FindAllStringIndex(t, -1); len(cuts) > 0 {
		if last := t[cuts[len(cuts)-1][1]:]; len(letterRuns(last)) > 0 {
			t = last
		}
	}
	return strings.NewReplacer("'", "", "’", "").Replace(t)
}

// workWords is the words of workTitle without articles.
func workWords(title string) []string {
	return slices.DeleteFunc(letterRuns(workTitle(title)), func(w string) bool {
		return w == "the" || w == "a" || w == "an" || w == "unabridged"
	})
}
