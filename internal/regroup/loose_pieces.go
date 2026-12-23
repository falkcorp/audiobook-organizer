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

func pieceOf(b ShatterBook) (piece, bool) {
	if m := pieceCDRe.FindStringSubmatch(strings.TrimSpace(b.TagTitle)); m != nil {
		disc, n := atoi(m[2]), atoi(m[4])
		discs := atoi(m[3])
		if disc >= 1 && disc <= discs {
			return piece{name: m[1], part: disc*100 + n, discs: discs}, true
		}
	}
	for _, name := range []string{b.Title, filepath.Base(filepath.Dir(b.FilePath))} {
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
		} else {
			continue
		}
		if p.part < 1 || (p.total > 0 && p.part > p.total) {
			continue
		}
		p.byFolder = true
		return p, true
	}
	return piece{}, false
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
	sets := map[string][]numberedPiece{}
	for _, m := range kept {
		p, ok := pieceOf(m.book)
		if !ok || m.book.NoFile || m.book.DurationSec >= bookLengthSec {
			continue
		}
		// Two authors can each have a "Furious Gulf", so the folder above the pieces
		// belongs to the key. A CD tag names the author itself.
		key := fmt.Sprintf("%v\x00%v\x00%d\x00%d", workWords(p.name), numbersIn(workTitle(p.name)), p.total, p.discs)
		if p.byFolder {
			key += "\x00" + filepath.Dir(filepath.Dir(m.book.FilePath))
		}
		sets[key] = append(sets[key], numberedPiece{m, p})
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
	slices.SortFunc(set, func(a, b numberedPiece) int {
		return cmp.Or(cmp.Compare(a.part, b.part), cmp.Compare(a.book.BookID, b.book.BookID))
	})
	first := set[0]
	members := make([]memberInfo, 0, len(set))
	secs, distinct, allTimed := 0, 0, true
	for i, m := range set {
		members = append(members, m.memberInfo)
		allTimed = allTimed && m.book.DurationSec > 0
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
	name := strings.TrimRight(first.name, " -_")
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
	// With every part here, or nearly, the whole book is about as long as the parts.
	// With many missing it can be any length above theirs.
	most := 0
	if allTimed && first.total > 0 && distinct*20 >= first.total*19 {
		most = secs + secs/10
	}
	whole, found := wholeCopy(first, secs, most, all)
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

// wholeCopy looks for a book with the pieces' title that is at least as long as they are
// together and, when most is set, no longer than that. Pieces that sit under one folder accept only a copy from that folder, the
// author's.
func wholeCopy(p numberedPiece, secs, most int, all []ShatterBook) (ShatterBook, bool) {
	want, wantNum := workWords(p.name), numbersIn(workTitle(p.name))
	root := ""
	if p.byFolder {
		root = filepath.Dir(filepath.Dir(p.book.FilePath)) + string(filepath.Separator)
	}
	var best ShatterBook
	for _, b := range all {
		if b.NoFile || b.DurationSec < bookLengthSec || b.DurationSec < secs-secs/20 || (most > 0 && b.DurationSec > most) ||
			!strings.HasPrefix(b.FilePath, root) || !slices.Equal(workWords(b.Title), want) ||
			!sameVolume(numbersIn(workTitle(b.Title)), wantNum) {
			continue
		}
		if best.BookID == "" || cmp.Or(cmp.Compare(b.DurationSec, best.DurationSec), cmp.Compare(b.BookID, best.BookID)) < 0 {
			best = b
		}
	}
	return best, best.BookID != ""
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

// workWords is the words of workTitle in any order, without articles.
func workWords(title string) []string {
	words := slices.DeleteFunc(letterRuns(workTitle(title)), func(w string) bool {
		return w == "the" || w == "a" || w == "an" || w == "unabridged"
	})
	slices.Sort(words)
	return slices.Compact(words)
}
