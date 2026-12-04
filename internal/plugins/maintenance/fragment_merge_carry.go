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
//   - narrator, asin, series (id, and the position with it): dedup.PlanFillEmpty's
//     rule. Only into an EMPTY survivor field, only from the value every
//     source that has one agrees on. A field the sources disagree on is a
//     conflict: the row is HELD at plan time (skipped_fill_conflict), because
//     picking one would be a guess.
//   - cover_url: the survivor's own is kept; when it has none, the first
//     source (in the order given: chapter order) that has one. A survivor
//     that has a cover FILE named for its id (metadata.CoverPathForBook,
//     which the cover routes serve before cover_url) has a cover too.
//   - author: a REAL author is one that names a person: realAuthorOf, which
//     counts a placeholder ("Unknown", "read by narrator") or the folder's own
//     name as missing. The members (survivor and sources) must agree on it: two
//     different real authors among them are a conflict, whoever the survivor
//     is, and the row is HELD (skipped_fill_conflict), because a set by
//     different authors is not one work. The rule is the numbered-set check's
//     (numberedSets: sameOrMissing over realAuthorID), applied on every path
//     that reaches the merge, the same-key groups included. It compares the
//     PRIMARY author only, which is all a plan from the library listing can
//     read; the credit list is not part of the agreement. When the survivor
//     has no real author and the sources agree on one, the survivor takes the
//     first agreeing source's credit list (its ordered credit rows, which is
//     how an author is always stored) and its primary. Placeholder credits the
//     survivor holds are replaced; a survivor holding a real credit anywhere
//     in its list is left alone.
//
// A field the user locked (database.LoadFieldLocks) is never written, and
// holds nothing: a conflict on a locked field is no conflict, because nothing
// is guessed. Apply reads the locks of the survivor; the plan reads them too,
// but only when there is something to carry (fragCarryPlan), so a library
// listing of thousands of rows asks the store for the few that matter. A
// source whose cover is only an id-named file (no cover_url) is not carried;
// the metadata writers always set both.
//
// UNDO. Every scalar write is journaled first as a metadata_update row (the
// revertable fields of undo.revertableBookFields), compare-and-set against
// the value the write replaced, so the operation revert puts the survivor's
// original fields back. The author is journaled as one merge_carry_author row
// (undo.ChangeTypeMergeCarryAuthor): the survivor's credit list and primary
// before, the list and primary written, reversed as a unit by the same
// compare-and-set the other credit moves use. The writes are idempotent: a
// resumed row finds the survivor already carrying the target and writes
// nothing.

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
	// the source whose credit list it takes.
	Author *carryAuthor
	// Conflicts names the fields the members disagree on: a field the survivor
	// lacks and the sources differ on, or an author the members differ on.
	Conflicts []string
}

// carryAuthor is a real author (realAuthorOf) of a book.
type carryAuthor struct {
	ID   int
	Name string
	// From is the source book whose credit list the survivor takes (set on a
	// plan's Author; empty on what carryEnv.realAuthor returns).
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
	// locks is the survivor's lock set; nil locks nothing.
	locks *database.FieldLocks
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

// planAuthorCarry decides the author: a conflict when the members' real
// authors differ (whoever the survivor is: a set by different authors is not
// one work), else a fill when the survivor has no real author and a source has
// one. See the file's header for the rule and why only the primary is compared.
func planAuthorCarry(survivor *database.Book, live []*database.Book, env carryEnv, plan *mergeCarryPlan) error {
	if env.realAuthor == nil {
		return nil
	}
	have, err := env.realAuthor(survivor)
	if err != nil {
		return fmt.Errorf("author of %s: %w", survivor.ID, err)
	}
	survivorHas := have != nil
	var fill *carryAuthor
	for _, s := range live {
		a, err := env.realAuthor(s)
		if err != nil {
			return fmt.Errorf("author of %s: %w", s.ID, err)
		}
		if a == nil {
			continue
		}
		if have != nil && a.ID != have.ID {
			plan.Conflicts = append(plan.Conflicts, fmt.Sprintf("author: the members are by different authors (%q, %q)", have.Name, a.Name))
			return nil
		}
		if have == nil {
			have = a
		}
		if fill == nil {
			c := *a
			c.From = s.ID
			fill = &c
		}
	}
	if !survivorHas && fill != nil && !env.locked(database.FieldKeyAuthorName) {
		plan.Author = fill
	}
	return nil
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
// is judged by the primary alone (see the file header); the survivor's field
// locks are read only when there is something to carry or to hold, which is
// few rows of the library.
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
	env := carryEnv{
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
		v := plan.Narrator
		err = step("narrator", func(cur *database.Book) bool { return emptyStr(cur.Narrator) }, func(b *database.Book) { b.Narrator = v })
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
// lock, compare-and-set against the primary the credits were read with. It
// reports whether it wrote anything.
//
// Idempotent and resumable. A survivor that already has a real author or a real
// credit is left alone (a finished or hand-fixed row). A run cut off between
// the credits and the primary finds the credits already the target: it writes
// the primary only, the journal row of the first half standing. A survivor's
// placeholder credits are replaced, never merged: the snapshot in the journal
// row is what the revert puts back.
func carryAuthorOnto(store OpsStore, w *repairs.Writer, dir, survivorID string, a *carryAuthor) (bool, error) {
	book, err := store.GetBookByID(survivorID)
	if err != nil || book == nil {
		return false, fmt.Errorf("read survivor %s: %v", survivorID, err)
	}
	if real, rerr := storeRealAuthor(store, book, dir); rerr != nil || real != nil {
		return false, rerr
	}
	want, err := carryAuthorCredits(store, survivorID, a)
	if err != nil {
		return false, err
	}
	target, err := store.GetAuthorByID(a.ID)
	if err != nil || target == nil {
		return false, fmt.Errorf("%w: author %d no longer exists", repairs.ErrChangedSincePlan, a.ID)
	}
	primaryBefore := intCopy(book.AuthorID)
	wroteCredits, leave := false, false
	_, err = w.ModifyCredits(survivorID, func(cur []database.BookAuthor) ([]database.BookAuthor, repairs.UndoEntry, error) {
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
					// is not as bare as the plan (which sees the primary only)
					// judged. Left alone; replacing the list would drop it.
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
