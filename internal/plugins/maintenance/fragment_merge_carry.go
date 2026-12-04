// file: internal/plugins/maintenance/fragment_merge_carry.go
// version: 1.0.0
// guid: 3e8f2c4a-6b1d-4f79-a05c-9d2e7b4c1a63
// last-edited: 2026-12-03

package maintenance

import (
	"encoding/json"
	"errors"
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
//     nothing. The store derives the junction from the column after a write, so
//     the carry journals both halves (undo.ChangeTypeMergeCarryNarrator).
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
// merge_carry_narrator row (the column and the junction before, the column
// written) and the author as one merge_carry_author row (the survivor's credit
// list and primary before, the list and primary written): a reverse that puts
// the column or the primary back alone would leave the credit rows on the carried
// cast. Their reverts judge each half on its own, so a run cut off between the two
// writes of the author carry (credits written, primary not) is finished by the
// revert instead of refused. The writes are idempotent: a resumed row finds the
// survivor already carrying the target and writes nothing.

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
		src string
		a   carryAuthor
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
		cands = append(cands, candidate{src: s.ID, a: *a})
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
		lists := make([][]string, len(cands))
		for i, c := range cands {
			if lists[i], err = env.creditedNames(c.src, c.a); err != nil {
				return err
			}
		}
		best, ok := mostCompleteCredit(lists)
		if slices.ContainsFunc(own, func(c carryCredit) bool { return c.Name != "" && realAuthorOf(c.Name, &c.AuthorID, env.dir) != nil }) {
			// A real credit behind a placeholder primary: the survivor is not
			// as bare as its primary says, and replacing the list would drop
			// it. Left alone, with one exception: the list IS the carry's
			// target already (a run cut off after the credits and before the
			// primary), where the primary is what is left to write.
			if !ok || !sameCreditNames(carryCreditNames(own), lists[best]) {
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

// carryCreditNames are the names of credits, in order (a dangling author has none).
func carryCreditNames(cs []carryCredit) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		if c.Name != "" {
			out = append(out, c.Name)
		}
	}
	return out
}

// sameCreditNames reports whether two credit lists name the same people in the
// same order (case and spacing aside, as authorname.CreditIncludes compares).
func sameCreditNames(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !authorname.CreditIncludes(a[i], b[i]) || !authorname.CreditIncludes(b[i], a[i]) {
			return false
		}
	}
	return true
}

// creditedNames are the names a source credits, in order: its junction, with
// its primary first when the junction does not hold it (a legacy book whose
// credit rows were never written), exactly the list carryAuthorCredits copies.
func (e carryEnv) creditedNames(src string, primary carryAuthor) ([]string, error) {
	cr, err := e.credits(src)
	if err != nil {
		return nil, fmt.Errorf("credits of %s: %w", src, err)
	}
	var names []string
	hasPrimary := false
	for _, c := range cr {
		hasPrimary = hasPrimary || c.AuthorID == primary.ID
		if c.Name != "" {
			names = append(names, c.Name)
		}
	}
	if !hasPrimary {
		names = append([]string{primary.Name}, names...)
	}
	return names, nil
}

func creditStrings(lists [][]string) []string {
	out := make([]string, len(lists))
	for i, l := range lists {
		out[i] = strconv.Quote(strings.Join(l, " & "))
	}
	return out
}

// mostCompleteCredit picks, among credit lists of the same work, the one whose
// credit covers every other list's (authorname.CreditIncludes on the joined
// names: case, initials and order do not count), the longest when several do,
// the first among equals. ok is false when no list covers the rest.
func mostCompleteCredit(lists [][]string) (int, bool) {
	joined := make([]string, len(lists))
	for i, l := range lists {
		joined[i] = strings.Join(l, " & ")
	}
	best := -1
	for k := range lists {
		covers := true
		for j := range lists {
			if !authorname.CreditIncludes(joined[k], joined[j]) {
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
	if err == nil && plan.Narrator != nil {
		var did bool
		did, err = carryNarratorOnto(store, w, survivorID, *plan.Narrator)
		if did {
			steps++
		}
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
	if err == nil && plan.Author != nil {
		var did bool
		did, err = carryAuthorOnto(store, w, dir, survivorID, plan.Author)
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

// carryNarratorOnto gives survivorID the narrator credit narrator, journaled
// first as one merge_carry_narrator row (the column and the junction as they
// are now), then written to the column under the book's write lock,
// compare-and-set against the column read; the store derives the junction from
// it. It reports whether it wrote anything.
//
// A survivor that already has a narrator, in the column or in the junction, is
// left alone: the junction is what ABS prefers, and the column write would make
// the store replace it with the carried cast, which the revert could not bring
// back. Idempotent: a resumed row finds the column carried and writes nothing.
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
	if rows == nil {
		rows = []database.BookNarrator{}
	}
	colBefore := strOf(cur.Narrator)
	oldV, err := json.Marshal(undo.MergeCarryNarratorBefore{Narrator: colBefore, Narrators: &rows})
	if err != nil {
		return false, fmt.Errorf("encode narrators of %s: %w", id, err)
	}
	newV, err := json.Marshal(undo.MergeCarryNarratorMove{Narrator: narrator})
	if err != nil {
		return false, fmt.Errorf("encode narrator carry of %s: %w", id, err)
	}
	return true, w.Step(id, undo.ChangeTypeMergeCarryNarrator, "narrator", string(oldV), string(newV), func() error {
		_, err := w.Modify(id, func(b *database.Book) error {
			if strOf(b.Narrator) != colBefore || !emptyStr(b.Narrator) {
				return fmt.Errorf("%w: survivor %s narrator is no longer %q as read", repairs.ErrChangedSincePlan, id, colBefore)
			}
			// The junction too, read again under the book's write lock: a narrator
			// credited since the first read would be replaced by the store's
			// column-to-junction sync, and the revert could not bring it back.
			now, nerr := store.GetBookNarrators(id)
			if nerr != nil {
				return fmt.Errorf("read narrators of %s: %w", id, nerr)
			}
			if len(now) > 0 {
				return fmt.Errorf("%w: survivor %s was credited a narrator since it was read", repairs.ErrChangedSincePlan, id)
			}
			b.Narrator = &narrator
			return nil
		})
		return err
	})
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
	if realAuthorOf(a.Name, &id, dir) == nil {
		return nil, nil
	}
	return &carryAuthor{ID: id, Name: a.Name}, nil
}

// carryAuthorCredits is the ordered credit list the survivor takes from the
// source book from: its junction in position order, renumbered 0..n-1 (the
// store breaks position ties by author id, which would change the filing
// author), rebound to survivorID, and the author the plan names put first when
// the source's junction does not hold it (a legacy book whose credit rows were
// never written).
func carryAuthorCredits(store OpsStore, survivorID string, a *carryAuthor) ([]database.BookAuthor, error) {
	src, err := store.GetBookAuthors(a.From)
	if err != nil {
		return nil, fmt.Errorf("read credits of %s: %w", a.From, err)
	}
	list := append([]database.BookAuthor(nil), src...)
	sort.SliceStable(list, func(i, j int) bool { return list[i].Position < list[j].Position })
	if !slices.ContainsFunc(list, func(c database.BookAuthor) bool { return c.AuthorID == a.ID }) {
		list = append([]database.BookAuthor{{AuthorID: a.ID, Role: "author"}}, list...)
	}
	for i := range list {
		list[i].BookID = survivorID
		list[i].Position = i
		if list[i].Role == "" {
			list[i].Role = "author"
		}
	}
	return list, nil
}

// carryAuthorOnto gives survivorID the author a: the credit list of the source
// and the primary, journaled as one merge_carry_author row inside the author
// lock (repairs.Writer.ModifyCredits), then the primary under the book's write
// lock, compare-and-set against the primary read INSIDE the author lock, the
// one the journaled snapshot names (a read before the lock could be stale, and
// would journal a primary the credits were not replacing). It reports whether it
// wrote anything.
//
// Idempotent and resumable. A survivor that already has a real author or a real
// credit is left alone (a finished or hand-fixed row). A run cut off between
// the credits and the primary finds the credits already the target: it writes
// the primary only, the journal row of the first half standing. If the primary
// write is refused (the compare-and-set found it changed) the credits stay
// written and the row is ErrPartiallyApplied; the operation revert finishes
// such a half-applied survivor (audiobooks revertMergeCarryAuthor). A survivor's
// placeholder credits are replaced, never merged: the snapshot in the journal
// row is what the revert puts back.
func carryAuthorOnto(store OpsStore, w *repairs.Writer, dir, survivorID string, a *carryAuthor) (bool, error) {
	want, err := carryAuthorCredits(store, survivorID, a)
	if err != nil {
		return false, err
	}
	target, err := store.GetAuthorByID(a.ID)
	if err != nil || target == nil {
		return false, fmt.Errorf("%w: author %d no longer exists", repairs.ErrChangedSincePlan, a.ID)
	}
	var primaryBefore *int
	wroteCredits, leave := false, false
	_, err = w.ModifyCredits(survivorID, func(cur []database.BookAuthor) ([]database.BookAuthor, repairs.UndoEntry, error) {
		book, gerr := store.GetBookByID(survivorID)
		if gerr != nil {
			return nil, repairs.UndoEntry{}, fmt.Errorf("read survivor %s: %w", survivorID, gerr)
		}
		if book == nil {
			return nil, repairs.UndoEntry{}, fmt.Errorf("%w: survivor %s vanished", repairs.ErrChangedSincePlan, survivorID)
		}
		primaryBefore = intCopy(book.AuthorID)
		real, rerr := storeRealAuthor(store, book, dir)
		if rerr != nil {
			return nil, repairs.UndoEntry{}, rerr
		}
		if real != nil {
			leave = true
			return nil, repairs.UndoEntry{}, database.ErrSkipBookAuthorsWrite
		}
		if undo.SameJunction(cur, want) {
			// Cut off after the credits: the primary is what is left.
			return nil, repairs.UndoEntry{}, database.ErrSkipBookAuthorsWrite
		}
		for _, c := range cur {
			ca, aerr := store.GetAuthorByID(c.AuthorID)
			if aerr != nil {
				return nil, repairs.UndoEntry{}, fmt.Errorf("read author %d: %w", c.AuthorID, aerr)
			}
			if ca != nil {
				id := ca.ID
				if realAuthorOf(ca.Name, &id, dir) != nil {
					// A real credit behind a placeholder primary: the survivor
					// is not as bare as the plan judged. Left alone; replacing
					// the list would drop it.
					leave = true
					return nil, repairs.UndoEntry{}, database.ErrSkipBookAuthorsWrite
				}
			}
		}
		after := append([]database.BookAuthor(nil), want...)
		snap, merr := json.Marshal(undo.TitleRelinkCreditsSnapshot{AuthorID: primaryBefore, Credits: append([]database.BookAuthor{}, cur...)})
		if merr != nil {
			return nil, repairs.UndoEntry{}, fmt.Errorf("encode credits of %s: %w", survivorID, merr)
		}
		id := a.ID
		move, merr := json.Marshal(undo.MergeCarryAuthorMove{IntoAuthorID: a.ID, CreditsAfter: &after, PrimaryAfter: &id})
		if merr != nil {
			return nil, repairs.UndoEntry{}, fmt.Errorf("encode author carry of %s: %w", survivorID, merr)
		}
		wroteCredits = true
		return want, repairs.UndoEntry{ChangeType: undo.ChangeTypeMergeCarryAuthor, Field: "book_authors",
			Old: string(snap), New: string(move)}, nil
	})
	if err != nil && !errors.Is(err, database.ErrSkipBookAuthorsWrite) {
		return false, err
	}
	if leave {
		return false, nil
	}
	if perr := w.SetPrimaryAuthorFrom(survivorID, primaryBefore, target); perr != nil {
		if wroteCredits {
			return true, fmt.Errorf("%w: survivor %s credits written but the primary was not: %w", repairs.ErrPartiallyApplied, survivorID, perr)
		}
		return false, perr
	}
	return true, nil
}
