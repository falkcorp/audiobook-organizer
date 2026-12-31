// file: internal/plugins/maintenance/version_group_primary_doubts.go
// guid: b74ea76f-c69d-4e30-957e-1baf3a6f196b

package maintenance

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// A group with no primary shows nothing today, so electing one adds a book to
// the library. In a look at 32 such groups of a real library 22 would have added
// a wrong one: the same book was already visible outside the group, or the copy
// was a single track or a piece stored as a book. The election only sees its own
// group. vgShowDoubts looks around it, and what it finds sends the row to review:
//
//   - a visible book has the ASIN, whoever its author is;
//   - a visible book of the author has the title, or one title holds the other
//     and the length is the same or half of the visible book's;
//   - another group of this plan would show the same book;
//   - the length is not the provider's, or there is none to compare with;
//   - the files don't add up to the book's length;
//   - the title or the author is none.
const (
	vgSameLength     = 0.02 // two recordings of one length
	vgProviderLength = 0.03 // a file against the provider's rounded minutes
	vgSwapLength     = 0.10 // a new main copy against the one it replaces
	vgHalf           = 0.55 // up to this share of another book is a part of it
)

var (
	vgBrackets = regexp.MustCompile(`\([^()]*\)|\[[^\[\]]*\]`)
	// vgFiller are words that one edition's title has and another's leaves out.
	vgFiller = map[string]bool{"the": true, "a": true, "an": true, "book": true, "volume": true, "vol": true,
		"unabridged": true, "abridged": true, "series": true, "novel": true, "audiobook": true}
	vgReadBy = regexp.MustCompile(`(?i)\b(?:read|narrated|performed)\s+by\b`)
)

// vgShown is a book a listener sees, or would see after this plan.
type vgShown struct {
	id, title, words string
	asin             string
	numbers          []string
	seconds          int
	group            string // the plan's group, "" for a book visible today
}

// vgTitle is a title's words and its numbers for the comparison.
func vgTitle(title string) (words string, numbers []string) {
	plain := vgBrackets.ReplaceAllString(title, " ")
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(strings.NewReplacer("'", "", "\u2019", "").Replace(plain)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if vgFiller[w] {
			continue
		}
		out = append(out, w)
		if strings.Trim(w, "0123456789") == "" {
			numbers = append(numbers, strings.TrimLeft(w, "0"))
		}
	}
	slices.Sort(numbers)
	return strings.Join(out, " "), numbers
}

// vgLastNames are the last names of an author credit.
func vgLastNames(author string) []string {
	var out []string
	for _, name := range util.SplitCreditNames(author) {
		if f := strings.Fields(name); len(f) > 0 && !authorname.IsPlaceholderAuthor(name) {
			out = append(out, strings.ToLower(f[len(f)-1]))
		}
	}
	return out
}

// vgSameWork says why b is the book a, or a part of it, or "".
func vgSameWork(a, b vgShown) string {
	if a.words == "" || b.words == "" {
		return ""
	}
	if len(a.numbers) > 0 && len(b.numbers) > 0 && !slices.Equal(a.numbers, b.numbers) {
		return ""
	}
	if a.words == b.words {
		return "has the same title"
	}
	pa, pb := " "+a.words+" ", " "+b.words+" "
	if !strings.Contains(pa, pb) && !strings.Contains(pb, pa) || a.seconds <= 0 || b.seconds <= 0 {
		return ""
	}
	switch {
	case vgLengthOff(a.seconds, b.seconds) <= vgSameLength:
		return "has a matching title and the same length"
	case float64(a.seconds) <= vgHalf*float64(b.seconds):
		return "has a matching title and is twice as long"
	}
	return ""
}

// vgLengthOff is how far a is from b, as a share of b.
func vgLengthOff(a, b int) float64 {
	d := float64(a-b) / float64(b)
	return max(d, -d)
}

// vgShowDoubts sets the rows of groups with no primary to review where the book
// they would show looks wrong. rows[i] is the row of groups[i].
func (f *vgPrimaryFixer) vgShowDoubts(st FixerStores, groups []vgRepairGroupReport, rows []repairs.Row) error {
	winners := map[int]*database.Book{}
	for i := range groups {
		g := &groups[i]
		if g.Error != "" || g.WinnerID == "" || g.Kind == vgDecisionDemoteNonLive || !vgWritable(g.Kind) {
			continue
		}
		var winner *database.Book
		var replaced []*database.Book
		for k := range g.planned {
			switch b := &g.planned[k]; {
			case b.ID == g.WinnerID:
				winner = b
			case b.IsPrimaryVersion != nil && *b.IsPrimaryVersion && !b.IsSoftDeleted():
				replaced = append(replaced, b)
			}
		}
		if winner == nil {
			continue
		}
		if g.ExplicitTrue == 0 {
			winners[i] = winner
			continue
		}
		doubts, err := vgSwapDoubts(st.OpsStore(), winner, replaced)
		if err != nil {
			return err
		}
		vgAddDoubts(&rows[i], doubts)
	}
	if len(winners) == 0 {
		return nil
	}
	store := st.OpsStore()
	books, err := store.GetAllBooksCoreComplete(0, 0)
	if err != nil {
		return fmt.Errorf("list books: %w", err)
	}
	names := map[int]string{}
	author := func(id *int) string {
		if id == nil {
			return ""
		}
		if n, ok := names[*id]; ok {
			return n
		}
		n := f.authorNameVia(st, &database.Book{AuthorID: id})
		names[*id] = n
		return n
	}
	// Books by the last names of their authors.
	shown := map[string][]vgShown{}
	byASIN := map[string][]vgShown{}
	add := func(s vgShown, by string) {
		s.words, s.numbers = vgTitle(s.title)
		if s.asin != "" {
			byASIN[s.asin] = append(byASIN[s.asin], s)
		}
		for _, n := range vgLastNames(by) {
			shown[n] = append(shown[n], s)
		}
	}
	for i := range books {
		b := &books[i]
		// A book merged into another that still carries the main mark is listed.
		if b.IsSoftDeleted() || !database.EffectiveIsPrimaryVersion(b.IsPrimaryVersion) {
			continue
		}
		add(vgShown{id: b.ID, title: b.Title, asin: vgASIN(b.ASIN), seconds: vgInt(b.Duration)}, author(b.AuthorID))
	}
	for i, w := range winners {
		add(vgShown{id: w.ID, title: w.Title, asin: vgASIN(w.ASIN), seconds: vgInt(w.Duration), group: groups[i].GroupID}, author(w.AuthorID))
	}
	for i, w := range winners {
		doubts, err := vgBookDoubts(store, w, author(w.AuthorID))
		if err != nil {
			return err
		}
		me := vgShown{id: w.ID, title: w.Title, asin: vgASIN(w.ASIN), seconds: vgInt(w.Duration)}
		me.words, me.numbers = vgTitle(w.Title)
		members := map[string]bool{}
		for k := range groups[i].planned {
			members[groups[i].planned[k].ID] = true
		}
		seen := map[string]bool{}
		doubt := func(s vgShown, why string) {
			if why == "" || seen[s.id] || members[s.id] {
				return
			}
			seen[s.id] = true
			where := "the visible book"
			if s.group != "" {
				where = "the book another group would show,"
			}
			doubts = append(doubts, fmt.Sprintf("%s %q (%s) %s", where, s.title, s.id, why))
		}
		for _, s := range byASIN[me.asin] {
			// Whatever its author and title say.
			doubt(s, "has the same ASIN")
		}
		for _, n := range vgLastNames(author(w.AuthorID)) {
			for _, s := range shown[n] {
				doubt(s, vgSameWork(me, s))
			}
		}
		vgAddDoubts(&rows[i], doubts)
	}
	return nil
}

func vgAddDoubts(r *repairs.Row, doubts []string) {
	if len(doubts) == 0 {
		return
	}
	slices.Sort(doubts)
	r.Risk = repairs.RiskReview
	r.Evidence = append(r.Evidence, doubts...)
	r.Reason = strings.TrimPrefix(r.Reason+"; check first: "+doubts[0], "; ")
}

// vgSwapDoubts says why the winner looks worse than the main copies it replaces.
// The election ranks the format before all else, so an m4b that holds its audio
// twice, or half of it, wins over a whole mp3 copy.
func vgSwapDoubts(store OpsStore, winner *database.Book, replaced []*database.Book) ([]string, error) {
	if store == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	if len(replaced) == 0 {
		return nil, nil // the winner is the main copy already
	}
	var out []string
	have, provider := vgInt(winner.Duration), vgInt(winner.AudibleRuntimeMin)*60
	for _, b := range replaced {
		if provider == 0 {
			provider = vgInt(b.AudibleRuntimeMin) * 60
		}
	}
	switch {
	case have <= 0:
		out = append(out, "the new main copy's length is unknown")
	case provider > 0 && vgLengthOff(have, provider) > vgProviderLength:
		out = append(out, fmt.Sprintf("the new main copy is %d minutes long, the provider says %d", have/60, provider/60))
	}
	files, err := store.GetBookFiles(winner.ID)
	if err != nil {
		return nil, fmt.Errorf("read files of %s: %w", winner.ID, err)
	}
	// A player plays what is on the disk, marked missing or not.
	sum := 0
	for i := range files {
		if sec, known := files[i].DurationSec(); known && vgOnDisk(&files[i]) {
			sum += sec
		}
	}
	if have > 0 && float64(sum) > float64(have)*(1+vgProviderLength) {
		out = append(out, fmt.Sprintf("the new main copy's files on the disk are %d minutes long, the book %d: it may play twice", sum/60, have/60))
	}
	for _, b := range replaced {
		if old := vgInt(b.Duration); provider == 0 && have > 0 && old > 0 && vgLengthOff(have, old) > vgSwapLength {
			out = append(out, fmt.Sprintf("the new main copy is %d minutes long, the present one (%s) %d", have/60, b.ID, old/60))
		}
		if vgASIN(winner.ASIN) != "" || vgASIN(b.ASIN) == "" {
			continue
		}
		files, err := store.GetBookFiles(b.ID)
		if err != nil {
			return nil, fmt.Errorf("read files of %s: %w", b.ID, err)
		}
		if len(files) > 0 && !slices.ContainsFunc(files, func(f database.BookFile) bool { return !vgOnDisk(&f) }) {
			out = append(out, fmt.Sprintf("the present main copy (%s) has an ASIN and all its files, the new one has no ASIN", b.ID))
		}
	}
	return out, nil
}

// vgOnDisk looks at the disk: the missing mark of a record can be out of date.
func vgOnDisk(f *database.BookFile) bool {
	fi, err := os.Stat(f.FilePath)
	return err == nil && fi.Mode().IsRegular()
}

// vgBookDoubts says what about the book itself looks like no whole book.
func vgBookDoubts(store OpsStore, b *database.Book, author string) ([]string, error) {
	var out []string
	words, _ := vgTitle(b.Title)
	byWords, _ := vgTitle(author)
	switch {
	case len(vgLastNames(author)) == 0:
		out = append(out, "the book has no author")
	case words == "" || words == byWords:
		out = append(out, "the title is none")
	case vgReadBy.MatchString(b.Title) || strings.Count(b.Title, "(") != strings.Count(b.Title, ")"):
		out = append(out, "the title is cut off or names the narrator")
	}
	have := vgInt(b.Duration)
	switch provider := vgInt(b.AudibleRuntimeMin) * 60; {
	case have <= 0:
		return append(out, "the book's length is unknown"), nil
	case provider <= 0:
		out = append(out, "there is no provider's length to tell a whole book from a part")
	case vgLengthOff(have, provider) > vgProviderLength:
		out = append(out, fmt.Sprintf("the book is %d minutes long, the provider says %d", have/60, provider/60))
	}
	files, err := store.GetBookFiles(b.ID)
	if err != nil {
		return nil, fmt.Errorf("read files of %s: %w", b.ID, err)
	}
	sum := 0
	for i := range files {
		if files[i].Missing {
			continue
		}
		sec, known := files[i].DurationSec()
		if !known {
			return out, nil // not measured: nothing to compare
		}
		sum += sec
	}
	if sum > 0 && vgLengthOff(sum, have) > vgProviderLength {
		out = append(out, fmt.Sprintf("its files are %d minutes long, the book %d", sum/60, have/60))
	}
	return out, nil
}

func vgASIN(p *string) string {
	if p == nil {
		return ""
	}
	return strings.ToUpper(strings.TrimSpace(*p))
}

func vgInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
