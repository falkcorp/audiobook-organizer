// file: internal/plugins/maintenance/fragment_merge_carry.go
// version: 1.0.1
// guid: 3e8f2c4a-6b1d-4f79-a05c-9d2e7b4c1a63
// last-edited: 2026-12-06

package maintenance

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// What a merge carries onto its survivor.
//
// A fragment merge retires every book but one into the survivor. The retired
// rows keep their own fields, but nothing a reader shows comes from them any
// more, so a field only the survivor lacked is lost to the library: the date
// the book was added (the survivor keeps its own, later, created date, so an
// old book lists as new), its cover, its narrator, and the identifiers a
// sibling carried.
//
// planMergeCarry decides, and carryOntoSurvivor writes, what ONE survivor takes
// from ANY set of books folded into it. Neither knows how the survivor was
// chosen or how the set was built, so a merge that assembles two sides (a
// primary copy and its source, each with its own survivor) calls them once per
// side with that side's survivor and members.
//
// WHAT IS CARRIED, and the rule for each:
//
//   - added_at: the earliest effective added time of the survivor and every
//     source (database.EarliestInheritedAddedAt), written only when strictly
//     earlier than the survivor's own. Never moves a date later.
//   - asin, series (id, and the position with it) and narrator:
//     dedup.PlanFillEmpty's rule. Only into an EMPTY survivor field, only from the
//     value every source that has one agrees on. A field the sources disagree
//     on is a conflict: the row is HELD at plan time (skipped_fill_conflict),
//     because picking one would be a guess. A survivor that has a narrator
//     credit in the book_narrators junction has a narrator even when its
//     column is empty (ABS prefers the junction): it is left alone, and holds
//     nothing. The column and the junction are written in ONE commit (the
//     narrators resolved before the lock, the junction checked empty under it),
//     and the carry journals both halves (undo.ChangeTypeMergeCarryNarrator).
//   - cover_url: the survivor's own is kept; when it has none, the first
//     source (in the order given: chapter order) that has one. A survivor
//     that has a cover FILE named for its id (metadata.CoverPathForBook,
//     which the cover routes serve before cover_url) has a cover too.
//   - author: a REAL author is one that names a person: realAuthorOf, which
//     counts a placeholder ("Unknown", "read by narrator") or the folder's own
//     name as missing. The carry is a FILL only. When the survivor has no real
//     author (no real primary and no real credit anywhere in its junction),
//     it takes the credit list of one source. Placeholder credits the survivor
//     holds are replaced, never merged. A survivor with a real primary or a
//     real credit is left alone and the row shows no author.
//
//     WHICH SOURCE'S LIST. Sources whose real authors agree (fragAuthorsDiffer:
//     case, initials and co-authors do not count as a difference) may still
//     carry different credit lists: [Bruce Wayne] on one chapter and
//     [Bruce Wayne, Dick Grayson] on another. The carry takes the MOST COMPLETE
//     list: the source whose credit covers every other agreeing source's
//     (authorname.CreditIncludes on the credited names), so a co-author is never
//     dropped; among equals, the first in chapter order. Its ordered credit
//     rows and its primary go onto the survivor. If no list covers the others
//     ([Bruce, Dick] against [Bruce, Alfred]) taking one would drop a co-author
//     the other credits: that is a conflict and the row is held.
//
//     DISAGREEING AUTHORS are not the carry's to hold: chapters by two different
//     real authors are not one work, and the existing rule for it (fragMixedAuthors,
//     skipped_mixed_authors) holds the row on the folder-set path and on the
//     same-key path alike; a join row keeps that hold (joinExisting clears only
//     the carry's own). The carry does not repeat the test, so the row's kind is
//     the established one. Handed sources that disagree anyway, planMergeCarry
//     fills nothing and reports it in AuthorDisagree, which carryOntoSurvivor
//     refuses as a repairs.ErrChangedSincePlan before its first write.
//
// A field the user locked (database.LoadFieldLocks) is never written, and
// holds nothing: a conflict on a locked field is no conflict, because nothing
// is guessed. Apply reads the locks of the survivor; the plan reads them too,
// but only when there is something to carry (fragCarryPlan), so a library
// listing of thousands of rows asks the store for the few that matter. A
// source whose cover is only an id-named file (no cover_url) is not carried;
// the metadata writers always set both.
//
// UNDO. Every scalar write (date added, ASIN, series, cover) is journaled first
// as a metadata_update row (the revertable fields of undo.revertableBookFields),
// compare-and-set against the value the write replaced, so the operation revert
// puts the survivor's original fields back. The narrator is journaled as one
// merge_carry_narrator row (the column and the junction before; the column and
// the junction written) and the author as one merge_carry_author row (the
// survivor's credit list and primary before; the list and primary written, and
// which snapshot authors were live): a reverse that puts the column or the
// primary back alone would leave the credit rows on the carried cast.
//
// ONE COMMIT. The narrator carry and the author carry are each one
// repairs.Writer.ModifyBookAndCredits commit (the store's ModifyBookCredits: the
// book row and both credit lists under the book's write stripe and both credit
// stripes), with the undo row journaled inside it, before the commit. What the
// carry decides (the survivor has no real author, the narrator junction is
// empty, the primary the row names as "before") it decides on what the commit is
// handed under the stripes, never on a read taken earlier, so a writer that
// lands between the carry's reads and its commit is seen and respected. There
// is no half-applied survivor (credits written, primary not). Narrator ids are
// resolved BEFORE the call (the commit runs under the stripes and makes no
// store write), so a refused commit can leave a narrator record created, as the
// store's own column-to-junction sync does.
//
// Rows journaled by the older two-step carry (credits, then the primary; the
// column, then a junction the store derived) still revert: the author row without
// snapshot_live finishes a half-applied book, and the narrator row without
// narrators_after compares the junction by the carried credit's people
// (audiobooks.revertMergeCarryAuthorTwoStep, checkCarriedNarrators). The writes
// are idempotent: a resumed row finds the survivor already carrying the target
// and writes nothing.

// carryFacts are the fields of one book the carry reads, held by value (a
// library listing keeps one per book, and must not pin its source rows).
type carryFacts struct {
	// AddedAt is the book's EFFECTIVE added time (zero when it has none).
	AddedAt                  time.Time
	Narrator, ASIN, CoverURL string
	SeriesID, SeriesSequence *int
	// AuthorID is the primary author as stored (nil none). Whether it is a
	// REAL author is the environment's to say (carryEnv.realAuthor).
	AuthorID *int
}

func intCopy(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func strOf(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func carryFactsOf(b *database.Book) carryFacts {
	c := carryFacts{Narrator: strOf(b.Narrator), ASIN: strOf(b.ASIN), CoverURL: strOf(b.CoverURL),
		SeriesID: intCopy(b.SeriesID), SeriesSequence: intCopy(b.SeriesSequence), AuthorID: intCopy(b.AuthorID)}
	if t := b.EffectiveAddedAt(); t != nil {
		c.AddedAt = *t
	}
	return c
}

func carryFactsOfCore(b *database.BookCore) carryFacts {
	c := carryFacts{Narrator: strOf(b.Narrator), ASIN: strOf(b.ASIN), CoverURL: strOf(b.CoverURL),
		SeriesID: intCopy(b.SeriesID), SeriesSequence: intCopy(b.SeriesSequence), AuthorID: intCopy(b.AuthorID)}
	if t := b.EffectiveAddedAt(); t != nil {
		c.AddedAt = *t
	}
	return c
}

// book is a stand-in row carrying just these facts, for the shared planner.
func (c carryFacts) book(id string) *database.Book {
	b := &database.Book{ID: id, SeriesID: c.SeriesID, SeriesSequence: c.SeriesSequence, AuthorID: c.AuthorID}
	set := func(dst **string, v string) {
		if v != "" {
			*dst = &v
		}
	}
	set(&b.Narrator, c.Narrator)
	set(&b.ASIN, c.ASIN)
	set(&b.CoverURL, c.CoverURL)
	if !c.AddedAt.IsZero() {
		t := c.AddedAt
		b.AddedAt = &t
	}
	return b
}

// mergeCarryPlan is what a carry would write; a nil field is not written.
type mergeCarryPlan struct {
	AddedAt        *time.Time
	Narrator       *string
	ASIN           *string
	CoverURL       *string
	SeriesID       *int
	SeriesSequence *int
	// Author is the real author the survivor is given (nil: none). From names
	// the source whose credit list it takes (the most complete one).
	Author *carryAuthor
	// Conflicts names the fields the members disagree on: a field the survivor
	// lacks and the sources differ on, or credit lists none of which covers the
	// others.
	Conflicts []string
	// AuthorDisagree is set when the sources are by different real authors, in
	// which case no author is carried. It holds nothing at plan time (the
	// existing mixed-authors rule does, upstream); carryOntoSurvivor refuses it.
	AuthorDisagree string
}

// carryAuthor is a real author (realAuthorOf) of a book.
type carryAuthor struct {
	ID   int
	Name string
	// From is the source book whose credit list the survivor takes (set on a
	// plan's Author; empty on what carryEnv.realAuthor returns). ID is that
	// source's primary author.
	From string
}

// summary is the plan as the row's preview shows it ("" when it writes
// nothing).
func (p mergeCarryPlan) summary() string {
	var parts []string
	if p.AddedAt != nil {
		parts = append(parts, "date added "+p.AddedAt.UTC().Format("2006-01-02"))
	}
	if p.Narrator != nil {
		parts = append(parts, "narrator "+strconv.Quote(*p.Narrator))
	}
	if p.ASIN != nil {
		parts = append(parts, "ASIN "+*p.ASIN)
	}
	if p.SeriesID != nil {
		s := "series " + strconv.Itoa(*p.SeriesID)
		if p.SeriesSequence != nil {
			s += " #" + strconv.Itoa(*p.SeriesSequence)
		}
		parts = append(parts, s)
	}
	if p.Author != nil {
		parts = append(parts, "author "+strconv.Quote(p.Author.Name))
	}
	if p.CoverURL != nil {
		parts = append(parts, "cover "+*p.CoverURL)
	}
	return strings.Join(parts, "; ")
}

// carryEnv is what planMergeCarry needs from outside the books.
type carryEnv struct {
	// seriesExists reports whether a series row exists (a source can name one
	// that was deleted, and a book write refuses a link to it).
	seriesExists func(id int) (bool, error)
	// ownCover reports whether the survivor has a cover file named for its id.
	// Asked only when the survivor has no cover_url and a source has one.
	ownCover func() bool
	// realAuthor is b's primary author when it names a person (realAuthorOf),
	// nil when b has none or only a placeholder. A book the environment cannot
	// see answers nil. nil (the function) skips the author entirely.
	realAuthor func(b *database.Book) (*carryAuthor, error)
	// dir is the folder the books were imported from ("" none): realAuthorOf's.
	dir string
	// credits reads a book's ordered author credits with each author's name.
	// nil skips what needs them: the survivor's own credits (a real credit
	// behind a placeholder primary leaves it alone) and the choice of the most
	// complete source list (the first agreeing source's is taken).
	credits func(bookID string) ([]carryCredit, error)
	// hasNarrators reports whether a book has narrator junction rows. nil
	// treats every book as having none.
	hasNarrators func(bookID string) (bool, error)
	// locks is the survivor's lock set; nil locks nothing.
	locks *database.FieldLocks
}

// carryCredit is one author credit of a book with the author's name ("" when
// the author row is gone).
type carryCredit struct {
	database.BookAuthor
	Name string
}

func (e carryEnv) locked(key string) bool { return e.locks != nil && e.locks.Locked(key) }

// noCarryAuthors is the author store PlanFillEmpty is given: the author is
// carried by planAuthorCarry, not by PlanFillEmpty (the survivor copy handed to
// it already has one, so its author branch never runs), so it is never asked.
type noCarryAuthors struct{}

func (noCarryAuthors) GetBookAuthors(string) ([]database.BookAuthor, error) { return nil, nil }

// planMergeCarry decides what survivor should take from sources (in chapter
// order; nil entries and the survivor itself are skipped). It reads nothing
// and writes nothing: both survivor and sources may be stand-ins.
func planMergeCarry(survivor *database.Book, sources []*database.Book, env carryEnv) (mergeCarryPlan, error) {
	var plan mergeCarryPlan
	live := make([]*database.Book, 0, len(sources))
	for _, s := range sources {
		if s != nil && s.ID != survivor.ID {
			live = append(live, s)
		}
	}
	if len(live) == 0 {
		return plan, nil
	}

	if first := database.EarliestInheritedAddedAt(live...); first != nil {
		if cur := survivor.EffectiveAddedAt(); cur == nil || first.Before(*cur) {
			u := first.UTC()
			plan.AddedAt = &u
		}
	}

	// PlanFillEmpty compares and tests emptiness on the raw strings, so it is
	// handed trimmed copies (never the rows themselves: a store may hand out
	// shared pointers): "Alfred" and "Alfred " agree, and a whitespace-only
	// narrator is empty.
	//
	// A field the user locked is never written, so it must not hold the row
	// either: the survivor copy handed to PlanFillEmpty carries a stand-in
	// value for each locked field, which PlanFillEmpty treats as "survivor
	// already has one" and neither fills nor reports a conflict on.
	// The author is filled by the carry itself, not by PlanFillEmpty (see
	// planAuthorCarry); the same stand-in keeps its author branch from running.
	keep := trimmedCarryCopy(survivor)
	stand := "locked"
	standID := 0
	keep.AuthorID = &standID
	if env.locked(database.FieldKeyNarrator) {
		keep.Narrator = &stand
	}
	if keep.Narrator == nil && env.hasNarrators != nil && slices.ContainsFunc(live, func(s *database.Book) bool { return !emptyStr(s.Narrator) }) {
		// A narrator credited in the junction is a narrator, whatever the column
		// says: left alone, and no conflict (the same stand-in as a lock).
		has, err := env.hasNarrators(survivor.ID)
		if err != nil {
			return plan, fmt.Errorf("read narrators of %s: %w", survivor.ID, err)
		}
		if has {
			keep.Narrator = &stand
		}
	}
	if env.locked(database.FieldKeyASIN) {
		keep.ASIN = &stand
	}
	if env.locked(database.FieldKeySeriesName) {
		keep.SeriesID = &standID
	}
	trimmedLive := make([]*database.Book, len(live))
	for i, s := range live {
		trimmedLive[i] = trimmedCarryCopy(s)
	}
	fills, err := dedup.PlanFillEmpty(noCarryAuthors{}, keep, trimmedLive)
	if err != nil {
		return plan, fmt.Errorf("fill-empty plan for %s: %w", survivor.ID, err)
	}
	plan.Conflicts = fills.Conflicts
	plan.Narrator = fills.Values.Narrator
	plan.ASIN = fills.Values.ASIN
	if id := fills.Values.SeriesID; id != nil {
		ok, err := env.seriesExists(*id)
		if err != nil {
			return plan, fmt.Errorf("read series %d: %w", *id, err)
		}
		if ok {
			plan.SeriesID = id
			if !env.locked(database.FieldKeySeriesPosition) {
				plan.SeriesSequence = fills.Values.SeriesSequence
			}
		}
	}

	if err := planAuthorCarry(survivor, live, env, &plan); err != nil {
		return plan, err
	}

	if !hasCoverURL(survivor) && !env.locked(database.FieldKeyCoverURL) {
		for _, s := range live {
			if !hasCoverURL(s) {
				continue
			}
			if env.ownCover == nil || !env.ownCover() {
				c := strings.TrimSpace(*s.CoverURL)
				plan.CoverURL = &c
			}
			break
		}
	}
	return plan, nil
}

// planAuthorCarry decides the author fill: nothing when the survivor already
// has a real author (primary or any credit), nothing when the sources are by
// different real authors (AuthorDisagree), else the most complete credit list
// among the agreeing sources. See the file's header for the rule.
func planAuthorCarry(survivor *database.Book, live []*database.Book, env carryEnv, plan *mergeCarryPlan) error {
	if env.realAuthor == nil {
		return nil
	}
	have, err := env.realAuthor(survivor)
	if err != nil {
		return fmt.Errorf("author of %s: %w", survivor.ID, err)
	}
	if have != nil {
		return nil
	}
	type candidate struct {
		src   string
		title string
		a     carryAuthor
	}
	var cands []candidate
	for _, s := range live {
		a, err := env.realAuthor(s)
		if err != nil {
			return fmt.Errorf("author of %s: %w", s.ID, err)
		}
		if a == nil {
			continue
		}
		for _, c := range cands {
			if fragAuthorsDiffer(c.a.Name, a.Name) {
				plan.AuthorDisagree = fmt.Sprintf("the sources are by different authors (%q, %q)", c.a.Name, a.Name)
				return nil
			}
		}
		cands = append(cands, candidate{src: s.ID, title: s.Title, a: *a})
	}
	if len(cands) == 0 || env.locked(database.FieldKeyAuthorName) {
		return nil
	}
	pick := 0
	if env.credits != nil {
		own, err := env.credits(survivor.ID)
		if err != nil {
			return fmt.Errorf("credits of %s: %w", survivor.ID, err)
		}
		targets := make([][]carryCredit, len(cands))
		lists := make([][]string, len(cands))
		for i, c := range cands {
			if targets[i], err = env.targetCredits(c.src, c.title, c.a, survivor.ID); err != nil {
				return err
			}
			lists[i] = carryCreditNames(targets[i])
		}
		best, ok := mostCompleteCredit(lists)
		if slices.ContainsFunc(own, func(c carryCredit) bool { return creditIsAuthor(c.Name, c.AuthorID, env.dir, survivor.Title) }) {
			// A real credit behind a placeholder primary: the survivor is not
			// as bare as its primary says, and replacing the list would drop
			// it. Left alone, with one exception: the list IS the carry's
			// target already (a run cut off after the credits and before the
			// primary), where the primary is what is left to write. "Is the
			// target" is the judgement carryAuthorOnto makes under the lock
			// (undo.SameJunction: the same people, roles and positions), not a
			// comparison of names, so the preview never promises an author the
			// apply then skips.
			if !ok || !undo.SameJunction(carryBookAuthors(own), carryBookAuthors(targets[best])) {
				return nil
			}
		}
		if !ok {
			plan.Conflicts = append(plan.Conflicts, fmt.Sprintf("author: the sources credit different co-authors and none of the lists covers the others (%s)",
				strings.Join(creditStrings(lists), " | ")))
			return nil
		}
		pick = best
	}
	fill := cands[pick].a
	fill.From = cands[pick].src
	plan.Author = &fill
	return nil
}

// creditIsAuthor reports whether a credit row names a person the carry counts
// as credited: its author row exists (name != "") and the name is not a
// placeholder ("Unknown", "read by narrator") nor the folder's own name
// (realAuthorOf). One predicate for the list a source is judged by and the list
// the survivor is given (both carryTarget) and for the survivor's own credits
// (planAuthorCarry), so they stay the same list. title is the title of the book
// the credit belongs to.
func creditIsAuthor(name string, authorID int, dir, title string) bool {
	return name != "" && realAuthorOf(name, &authorID, dir, title) != nil
}

// carryTarget is the ordered credit list a survivor takes from a source whose
// credits are src (a book's credits with each author's name): the source's
// junction in position order without the credits that name no one
// (creditIsAuthor: a dangling author, a placeholder), the author the plan names
// (primary) put first when the source's junction does not hold it (a legacy book
// whose credit rows were never written), renumbered 0..n-1 (the store breaks
// position ties by author id, which would change the filing author) and rebound
// to survivorID. It is the one definition of that list: the names a source is
// judged by (carryCreditNames), what the plan compares the survivor's own list
// with, and what carryAuthorOnto writes are all this list, so they cannot drift.
func carryTarget(src []carryCredit, primary carryAuthor, survivorID, dir, srcTitle string) []carryCredit {
	sorted := append([]carryCredit(nil), src...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Position < sorted[j].Position })
	list := make([]carryCredit, 0, len(sorted)+1)
	for _, c := range sorted {
		if creditIsAuthor(c.Name, c.AuthorID, dir, srcTitle) {
			list = append(list, c)
		}
	}
	if !slices.ContainsFunc(list, func(c carryCredit) bool { return c.AuthorID == primary.ID }) {
		first := carryCredit{BookAuthor: database.BookAuthor{AuthorID: primary.ID, Role: "author"}, Name: primary.Name}
		list = append([]carryCredit{first}, list...)
	}
	for i := range list {
		list[i].BookID = survivorID
		list[i].Position = i
		if list[i].Role == "" {
			list[i].Role = "author"
		}
	}
	return list
}

// carryCreditNames are the names of a credit list, in order.
func carryCreditNames(cs []carryCredit) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.Name
	}
	return out
}

// carryBookAuthors are the credit rows of a credit list, in order.
func carryBookAuthors(cs []carryCredit) []database.BookAuthor {
	out := make([]database.BookAuthor, len(cs))
	for i, c := range cs {
		out[i] = c.BookAuthor
	}
	return out
}

// targetCredits is the list survivorID takes from source src (carryTarget), read
// through the environment's credits.
func (e carryEnv) targetCredits(src, srcTitle string, primary carryAuthor, survivorID string) ([]carryCredit, error) {
	cr, err := e.credits(src)
	if err != nil {
		return nil, fmt.Errorf("credits of %s: %w", src, err)
	}
	return carryTarget(cr, primary, survivorID, e.dir, srcTitle), nil
}

func creditStrings(lists [][]string) []string {
	out := make([]string, len(lists))
	for i, l := range lists {
		out[i] = strconv.Quote(strings.Join(l, " & "))
	}
	return out
}

// mostCompleteCredit picks, among credit lists of the same work, the one that
// covers every other list (creditCovers), the longest when several do, the first
// among equals. ok is false when no list covers the rest.
func mostCompleteCredit(lists [][]string) (int, bool) {
	best := -1
	for k := range lists {
		covers := true
		for j := range lists {
			if !creditCovers(lists[k], lists[j]) {
				covers = false
				break
			}
		}
		if covers && (best < 0 || len(lists[k]) > len(lists[best])) {
			best = k
		}
	}
	return best, best >= 0
}

// creditCovers reports whether every name in want is credited by some name in
// have, compared name against name (authorname.CreditIncludes: case, initials
// punctuation and the "Surname, Given" inversion do not count). Per name, never
// on the joined list: a "Wayne, Bruce" written as Surname, Given must not be
// cut in two by the list's own commas.
func creditCovers(have, want []string) bool {
	for _, w := range want {
		if !slices.ContainsFunc(have, func(h string) bool { return authorname.CreditIncludes(h, w) }) {
			return false
		}
	}
	return true
}

// trimmedCarryCopy is a shallow copy of b whose narrator and ASIN are trimmed
// (nil when nothing is left). The pointers it keeps are shared, never written.
func trimmedCarryCopy(b *database.Book) *database.Book {
	c := *b
	c.Narrator = trimmedStrPtr(b.Narrator)
	c.ASIN = trimmedStrPtr(b.ASIN)
	return &c
}

func trimmedStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := strings.TrimSpace(*p)
	if v == "" {
		return nil
	}
	return &v
}

func hasCoverURL(b *database.Book) bool {
	return b.CoverURL != nil && strings.TrimSpace(*b.CoverURL) != ""
}

// fragCarryPlan is the carry of a no-parent row, planned from the library
// listing: what the preview shows, and where a conflict holds the row. The
// survivor is plan.SurvivorID. The listing holds no credit rows, so the author
// is judged by the primary alone, and the credit rows (the survivor's own, and
// the sources' to pick the most complete list) and the survivor's narrator
// junction are read through lib only for a row where an author or narrator fill
// is in view; the survivor's field locks are read only when there is something
// to carry or to hold. Both are few rows of the library. A library built without
// a store reads neither (lib.carryStore nil).
func fragCarryPlan(lib *fragLibrary, plan *fragGroupPlan, rootDir string) (mergeCarryPlan, error) {
	sb, ok := lib.books[plan.SurvivorID]
	if !ok {
		return mergeCarryPlan{}, nil
	}
	sources := make([]*database.Book, 0, len(plan.Members)+len(plan.Copies))
	for _, id := range planSourceIDs(plan) {
		if b, ok := lib.books[id]; ok {
			sources = append(sources, b.carry.book(id))
		}
	}
	survivor := sb.carry.book(plan.SurvivorID)
	// The credit and narrator readers are literals over lib.carryStore (not
	// func fields read off lib), so the fixer-stores pass follows them to the
	// store they read; absent a store they stay nil, which skips what needs them.
	var credits func(bookID string) ([]carryCredit, error)
	var hasNarrators func(bookID string) (bool, error)
	if st := lib.carryStore; st != nil {
		credits = func(id string) ([]carryCredit, error) { return storeCredits(st, id) }
		hasNarrators = func(id string) (bool, error) { return storeHasNarrators(st, id) }
	}
	env := carryEnv{
		dir:          plan.Dir,
		credits:      credits,
		hasNarrators: hasNarrators,
		seriesExists: func(id int) (bool, error) { _, ok := lib.series[id]; return ok, nil },
		ownCover:     func() bool { return rootDir != "" && metadata.CoverPathForBook(rootDir, plan.SurvivorID) != "" },
		realAuthor: func(b *database.Book) (*carryAuthor, error) {
			fb, ok := lib.books[b.ID]
			if !ok {
				return nil, nil
			}
			id := lib.realAuthorID(fb, plan.Dir)
			if id == nil {
				return nil, nil
			}
			return &carryAuthor{ID: *id, Name: lib.authors[*id]}, nil
		},
	}
	carry, err := planMergeCarry(survivor, sources, env)
	if err != nil || lib.survivorLocks == nil || (len(carry.Conflicts) == 0 && carry.summary() == "") {
		return carry, err
	}
	// A locked field is never written and a conflict on it guesses nothing:
	// read the survivor's locks and plan again with them.
	locks, err := lib.survivorLocks(plan.SurvivorID)
	if err != nil {
		return mergeCarryPlan{}, fmt.Errorf("field locks of %s unreadable: %w", plan.SurvivorID, err)
	}
	env.locks = locks
	return planMergeCarry(survivor, sources, env)
}

// planSourceIDs are the books a no-parent row folds into its survivor, in
// chapter order, then its renamed copies: everything the row retires.
func planSourceIDs(plan *fragGroupPlan) []string {
	ids := make([]string, 0, len(plan.Members)+len(plan.Copies))
	for _, m := range plan.Members {
		if m.Frag.Book.ID != plan.SurvivorID {
			ids = append(ids, m.Frag.Book.ID)
		}
	}
	for _, cp := range plan.Copies {
		ids = append(ids, cp.Frag.Book.ID)
	}
	return ids
}

// carryOntoSurvivor writes onto survivorID what planMergeCarry decides from
// the books sourceIDs (in chapter order), and returns the number of journaled
// steps made. dir is the folder the books were imported from ("" when there is
// none): the author test needs it (realAuthorOf). A source that no longer
// exists is skipped; a survivor that does not is an error. A field the members
// disagree on stops it before the first write, as a repairs.ErrChangedSincePlan
// (the plan holds such a row).
func carryOntoSurvivor(store OpsStore, w *repairs.Writer, rootDir, dir, survivorID string, sourceIDs []string) (int, error) {
	survivor, err := store.GetBookByID(survivorID)
	if err != nil || survivor == nil {
		return 0, fmt.Errorf("read survivor %s: %v", survivorID, err)
	}
	sources := make([]*database.Book, 0, len(sourceIDs))
	for _, id := range sourceIDs {
		b, err := store.GetBookByID(id)
		if err != nil {
			return 0, fmt.Errorf("read %s: %w", id, err)
		}
		sources = append(sources, b)
	}
	locks, err := database.LoadFieldLocks(store, survivorID)
	if err != nil {
		return 0, fmt.Errorf("field locks of %s unreadable: %w", survivorID, err)
	}
	plan, err := planMergeCarry(survivor, sources, carryEnv{
		dir:          dir,
		credits:      func(id string) ([]carryCredit, error) { return storeCredits(store, id) },
		hasNarrators: func(id string) (bool, error) { return storeHasNarrators(store, id) },
		seriesExists: func(id int) (bool, error) {
			s, err := store.GetSeriesByID(id)
			return s != nil, err
		},
		ownCover: func() bool { return rootDir != "" && metadata.CoverPathForBook(rootDir, survivorID) != "" },
		realAuthor: func(b *database.Book) (*carryAuthor, error) {
			return storeRealAuthor(store, b, dir)
		},
		locks: &locks,
	})
	if err != nil {
		return 0, err
	}
	if plan.AuthorDisagree != "" {
		// The plan holds such a row (fragMixedAuthors); a set that turned
		// mixed since is refused before anything is written.
		plan.Conflicts = append(plan.Conflicts, "author: "+plan.AuthorDisagree)
	}
	if len(plan.Conflicts) > 0 {
		return 0, fmt.Errorf("%w: the sources of survivor %s disagree: %s", repairs.ErrChangedSincePlan, survivorID, strings.Join(plan.Conflicts, "; "))
	}
	steps := 0
	step := func(field string, still func(cur *database.Book) bool, set func(b *database.Book)) error {
		did, err := carryField(store, w, survivorID, field, still, set)
		if did {
			steps++
		}
		return err
	}
	if t := plan.AddedAt; t != nil {
		err = step("added_at",
			func(cur *database.Book) bool {
				e := cur.EffectiveAddedAt()
				return e == nil || t.Before(*e)
			},
			func(b *database.Book) { b.AddedAt = t })
	}
	if err == nil && plan.ASIN != nil {
		v := plan.ASIN
		err = step("asin", func(cur *database.Book) bool { return emptyStr(cur.ASIN) }, func(b *database.Book) { b.ASIN = v })
	}
	if err == nil && plan.SeriesID != nil {
		var did bool
		did, err = carrySeries(store, w, survivorID, plan)
		if did {
			steps++
		}
	}
	// The author goes before the narrator: the narrator credit is resolved
	// against the survivor's authors as they stand (carryNarratorOnto), so an
	// author the carry has just given the survivor is dropped from the narrator
	// junction as the store's own sync would drop it, instead of being left in it
	// beside the column.
	if err == nil && plan.Author != nil {
		var did bool
		did, err = carryAuthorOnto(store, w, dir, survivorID, plan.Author)
		if did {
			steps++
		}
	}
	if err == nil && plan.Narrator != nil {
		var did bool
		did, err = carryNarratorOnto(store, w, survivorID, *plan.Narrator)
		if did {
			steps++
		}
	}
	if err == nil && plan.CoverURL != nil {
		v := plan.CoverURL
		err = step("cover_url", func(cur *database.Book) bool { return !hasCoverURL(cur) }, func(b *database.Book) { b.CoverURL = v })
	}
	return steps, err
}

func emptyStr(p *string) bool { return p == nil || strings.TrimSpace(*p) == "" }

// carryField journals and makes one field write. The journal row records the
// value read NOW (not the one planning saw), and the write re-checks, inside
// ModifyBook, that the field is still the one journaled and still needs the
// carry. A field that no longer needs it (a resumed row's carry already made)
// writes and journals nothing.
func carryField(store OpsStore, w *repairs.Writer, id, field string, still func(cur *database.Book) bool, set func(b *database.Book)) (bool, error) {
	cur, err := store.GetBookByID(id)
	if err != nil || cur == nil {
		return false, fmt.Errorf("read survivor %s: %v", id, err)
	}
	if !still(cur) {
		return false, nil
	}
	oldV, err := database.RenderBookField(cur, field)
	if err != nil {
		return false, err
	}
	next := *cur
	set(&next)
	newV, err := database.RenderBookField(&next, field)
	if err != nil {
		return false, err
	}
	return true, w.Step(id, "metadata_update", field, oldV, newV, func() error {
		_, err := w.Modify(id, func(b *database.Book) error {
			if now, rerr := database.RenderBookField(b, field); rerr != nil || now != oldV || !still(b) {
				return fmt.Errorf("%w: survivor %s %s is no longer %q as read", repairs.ErrChangedSincePlan, id, field, oldV)
			}
			set(b)
			return nil
		})
		return err
	})
}

// storeCredits is a book's author credits in position order with each author's
// name (a dangling author answers with no name).
func storeCredits(store OpsStore, bookID string) ([]carryCredit, error) {
	rows, err := store.GetBookAuthors(bookID)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Position < rows[j].Position })
	out := make([]carryCredit, 0, len(rows))
	for _, r := range rows {
		a, err := store.GetAuthorByID(r.AuthorID)
		if err != nil {
			return nil, fmt.Errorf("read author %d: %w", r.AuthorID, err)
		}
		c := carryCredit{BookAuthor: r}
		if a != nil {
			c.Name = a.Name
		}
		out = append(out, c)
	}
	return out, nil
}

func storeHasNarrators(store OpsStore, bookID string) (bool, error) {
	rows, err := store.GetBookNarrators(bookID)
	return len(rows) > 0, err
}

// carryNarratorOnto gives survivorID the narrator credit narrator: the column
// and the book_narrators junction, written in ONE commit (repairs.Writer
// ModifyBookAndCredits: the book's write stripe and both credit stripes), with
// the undo row (one merge_carry_narrator row: the column and junction before,
// the column and junction written) journaled inside it, before the commit. It
// reports whether it wrote anything.
//
// The junction is not left to the store's column-to-junction sync, which runs
// after the book's stripe is released and under a different stripe from the
// writers of book_narrators: a narrator credited between the check and the sync
// would be replaced by it, and the revert could not bring it back. The narrator
// ids are resolved BEFORE the lock (the resolver may create narrator records,
// which takes the name-index and ID-counter locks), by the rule the sync uses
// (database.NarratorCreditResolver); the commit then checks, under all three
// stripes, that the column is still empty and the junction still has no rows,
// and writes both. A credit the rule does not accept as people (junk, or only
// the book's own authors) leaves the junction as it was, as the sync would.
//
// A survivor that already has a narrator, in the column or in the junction, is
// left alone: the junction is what ABS prefers. Idempotent: a resumed row finds
// the column carried and writes nothing.
func carryNarratorOnto(store OpsStore, w *repairs.Writer, id, narrator string) (bool, error) {
	cur, err := store.GetBookByID(id)
	if err != nil || cur == nil {
		return false, fmt.Errorf("read survivor %s: %v", id, err)
	}
	if !emptyStr(cur.Narrator) {
		return false, nil
	}
	rows, err := store.GetBookNarrators(id)
	if err != nil {
		return false, fmt.Errorf("read narrators of %s: %w", id, err)
	}
	if len(rows) > 0 {
		return false, nil
	}
	resolver, ok := database.AsCapability[database.NarratorCreditResolver](store)
	if !ok {
		return false, fmt.Errorf("%w: the store cannot resolve narrator credits (book %s)", database.ErrBookCreditsUnsupported, id)
	}
	authors, err := database.LiveBookAuthorNames(store, cur)
	if err != nil {
		return false, err
	}
	resolved, verdict, err := resolver.ResolveNarratorCredit(id, narrator, authors)
	if err != nil {
		return false, fmt.Errorf("resolve narrator credit of %s: %w", id, err)
	}
	if verdict != util.NarratorCreditPeople {
		resolved = nil
	}
	colBefore := strOf(cur.Narrator)
	wrote := false
	_, err = w.ModifyBookAndCredits(id, func(b *database.Book, c *database.BookCreditsEdit) (repairs.UndoEntry, error) {
		if strOf(b.Narrator) != colBefore || !emptyStr(b.Narrator) {
			return repairs.UndoEntry{}, fmt.Errorf("%w: survivor %s narrator is no longer %q as read", repairs.ErrChangedSincePlan, id, colBefore)
		}
		// The junction as it is under the lock: a narrator credited since the
		// first read would be replaced by this write.
		if len(c.Narrators) > 0 {
			return repairs.UndoEntry{}, fmt.Errorf("%w: survivor %s was credited a narrator since it was read", repairs.ErrChangedSincePlan, id)
		}
		after := make([]database.BookNarrator, len(resolved))
		copy(after, resolved)
		oldV, merr := json.Marshal(undo.MergeCarryNarratorBefore{Narrator: colBefore, Narrators: &[]database.BookNarrator{}})
		if merr != nil {
			return repairs.UndoEntry{}, fmt.Errorf("encode narrators of %s: %w", id, merr)
		}
		newV, merr := json.Marshal(undo.MergeCarryNarratorMove{Narrator: narrator, NarratorsAfter: &after})
		if merr != nil {
			return repairs.UndoEntry{}, fmt.Errorf("encode narrator carry of %s: %w", id, merr)
		}
		b.Narrator = &narrator
		c.Narrators = after
		wrote = true
		return repairs.UndoEntry{ChangeType: undo.ChangeTypeMergeCarryNarrator, Field: "narrator", Old: string(oldV), New: string(newV)}, nil
	})
	return wrote && err == nil, err
}

// carrySeries journals and makes the series link, with its position when the
// plan has one. Two rows (series_id, series_sequence): the revert restores a
// position only paired with the link it was numbered in.
func carrySeries(store OpsStore, w *repairs.Writer, id string, plan mergeCarryPlan) (bool, error) {
	cur, err := store.GetBookByID(id)
	if err != nil || cur == nil {
		return false, fmt.Errorf("read survivor %s: %v", id, err)
	}
	if cur.SeriesID != nil {
		return false, nil
	}
	seqOf := func(b *database.Book) bool { return plan.SeriesSequence != nil && b.SeriesSequence == nil }
	if seqOf(cur) {
		if err := w.Journal(id, "metadata_update", "series_sequence", "", strconv.Itoa(*plan.SeriesSequence)); err != nil {
			return false, err
		}
	}
	return true, w.Step(id, "metadata_update", "series_id", "", strconv.Itoa(*plan.SeriesID), func() error {
		_, err := w.Modify(id, func(b *database.Book) error {
			if b.SeriesID != nil {
				return fmt.Errorf("%w: survivor %s now has a series", repairs.ErrChangedSincePlan, id)
			}
			b.SeriesID = plan.SeriesID
			if seqOf(b) {
				b.SeriesSequence = plan.SeriesSequence
			}
			return nil
		})
		return err
	})
}

// storeRealAuthor is b's primary author when it names a person, read from the
// store (a merged-away author answers as the author it was merged into): the
// apply-time twin of the library snapshot's lib.realAuthorID. A dangling id
// counts as no author.
func storeRealAuthor(store OpsStore, b *database.Book, dir string) (*carryAuthor, error) {
	if b == nil || b.AuthorID == nil {
		return nil, nil
	}
	a, err := store.GetAuthorByID(*b.AuthorID)
	if err != nil {
		return nil, fmt.Errorf("read author %d: %w", *b.AuthorID, err)
	}
	if a == nil {
		return nil, nil
	}
	id := a.ID
	if realAuthorOf(a.Name, &id, dir, b.Title) == nil {
		return nil, nil
	}
	return &carryAuthor{ID: id, Name: a.Name}, nil
}

// carryAuthorCredits is the ordered credit list the survivor takes from the
// source book a.From (carryTarget over the source's stored credits).
func carryAuthorCredits(store OpsStore, survivorID string, a *carryAuthor, dir string) ([]database.BookAuthor, error) {
	src, err := storeCredits(store, a.From)
	if err != nil {
		return nil, fmt.Errorf("read credits of %s: %w", a.From, err)
	}
	from, err := store.GetBookByID(a.From)
	if err != nil {
		return nil, fmt.Errorf("read source %s: %w", a.From, err)
	}
	title := ""
	if from != nil {
		title = from.Title
	}
	return carryBookAuthors(carryTarget(src, *a, survivorID, dir, title)), nil
}

// carryAuthorOnto gives survivorID the author a: the credit list of the source
// and the primary, written in ONE commit (repairs.Writer ModifyBookAndCredits:
// the book's write stripe and both credit stripes), with the undo row (one
// merge_carry_author row: the survivor's credits and primary before, the list
// and primary written, and which snapshot authors were live) journaled inside
// it, before the commit. Everything the carry decides is decided on what the
// commit is handed under the stripes: the primary the snapshot names is the one
// the write replaces, never one read earlier. There is no half-applied survivor
// (credits written, primary not). It reports whether it wrote anything.
//
// Idempotent. A survivor that already has a real author or a real credit is
// left alone (a finished or hand-fixed row), and so is one whose credits are
// already the target with the primary the target's (the older two-step carry's
// finished state). A survivor's placeholder credits are replaced, never merged:
// the snapshot in the journal row is what the revert puts back.
func carryAuthorOnto(store OpsStore, w *repairs.Writer, dir, survivorID string, a *carryAuthor) (bool, error) {
	want, err := carryAuthorCredits(store, survivorID, a, dir)
	if err != nil {
		return false, err
	}
	target, err := store.GetAuthorByID(a.ID)
	if err != nil || target == nil {
		return false, fmt.Errorf("%w: author %d no longer exists", repairs.ErrChangedSincePlan, a.ID)
	}
	wrote := false
	_, err = w.ModifyBookAndCredits(survivorID, func(book *database.Book, c *database.BookCreditsEdit) (repairs.UndoEntry, error) {
		real, rerr := storeRealAuthor(store, book, dir)
		if rerr != nil {
			return repairs.UndoEntry{}, rerr
		}
		if real != nil {
			return repairs.UndoEntry{}, database.ErrSkipBookWrite
		}
		// A list that is the target already (the older carry cut off after the
		// credits, or a survivor that already credits exactly that cast) has the
		// primary left to write; "the target" is undo.SameJunction (the same
		// people, roles and positions), the judgement planAuthorCarry makes too.
		// Any other list must hold no
		// real credit: a real credit behind a placeholder primary means the
		// survivor is not as bare as the plan judged, and replacing the list
		// would drop it.
		if !undo.SameJunction(c.Authors, want) {
			for _, cr := range c.Authors {
				ca, aerr := store.GetAuthorByID(cr.AuthorID)
				if aerr != nil {
					return repairs.UndoEntry{}, fmt.Errorf("read author %d: %w", cr.AuthorID, aerr)
				}
				if ca != nil {
					id := ca.ID
					if realAuthorOf(ca.Name, &id, dir, book.Title) != nil {
						return repairs.UndoEntry{}, database.ErrSkipBookWrite
					}
				}
			}
		}
		primaryBefore := intCopy(book.AuthorID)
		live, lerr := snapshotLiveAuthors(store, primaryBefore, c.Authors)
		if lerr != nil {
			return repairs.UndoEntry{}, lerr
		}
		after := append([]database.BookAuthor(nil), want...)
		snap, merr := json.Marshal(undo.TitleRelinkCreditsSnapshot{AuthorID: primaryBefore, Credits: append([]database.BookAuthor{}, c.Authors...)})
		if merr != nil {
			return repairs.UndoEntry{}, fmt.Errorf("encode credits of %s: %w", survivorID, merr)
		}
		id := a.ID
		move, merr := json.Marshal(undo.MergeCarryAuthorMove{IntoAuthorID: a.ID, CreditsAfter: &after, PrimaryAfter: &id, SnapshotLive: &live})
		if merr != nil {
			return repairs.UndoEntry{}, fmt.Errorf("encode author carry of %s: %w", survivorID, merr)
		}
		primary := *target
		book.AuthorID, book.Author = &id, &primary
		c.Authors = after
		wrote = true
		return repairs.UndoEntry{ChangeType: undo.ChangeTypeMergeCarryAuthor, Field: "book_authors",
			Old: string(snap), New: string(move)}, nil
	})
	return wrote && err == nil, err
}

// snapshotLiveAuthors are the authors of a snapshot (the primary and every
// credit) that resolve to a live row of their own id, in first-seen order,
// never nil: the list the journal row carries so the revert checks only these
// (undo.MergeCarryAuthorMove.SnapshotLive).
func snapshotLiveAuthors(store OpsStore, primary *int, credits []database.BookAuthor) ([]int, error) {
	live := []int{}
	seen := map[int]bool{}
	check := func(id int) error {
		if seen[id] {
			return nil
		}
		seen[id] = true
		ok, err := undo.AuthorIsLive(store.GetAuthorByID, id)
		if err != nil {
			return fmt.Errorf("read author %d: %w", id, err)
		}
		if ok {
			live = append(live, id)
		}
		return nil
	}
	if primary != nil {
		if err := check(*primary); err != nil {
			return nil, err
		}
	}
	for _, c := range credits {
		if err := check(c.AuthorID); err != nil {
			return nil, err
		}
	}
	return live, nil
}
