// file: internal/plugins/maintenance/fragment_merge_carry.go
// version: 1.0.0
// guid: 3e8f2c4a-6b1d-4f79-a05c-9d2e7b4c1a63
// last-edited: 2026-12-03

package maintenance

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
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
//
// A field the user locked (database.LoadFieldLocks) is never written; locks
// are read at apply time only (the plan has no store). The author is not
// carried: a fill-empty author is a credit-junction write with no revertable
// metadata_update row, and the fragment planner already holds a set whose
// members disagree on the author. A source whose cover is only an id-named
// file (no cover_url) is not carried either; the metadata writers always set
// both.
//
// UNDO. Every write is journaled first as a metadata_update row (the
// revertable fields of undo.revertableBookFields), compare-and-set against
// the value the write replaced, so the operation revert puts the survivor's
// original fields back. The writes are idempotent: a resumed row finds the
// survivor already carrying the target and writes nothing.

// carryFacts are the fields of one book the carry reads, held by value (a
// library listing keeps one per book, and must not pin its source rows).
type carryFacts struct {
	// AddedAt is the book's EFFECTIVE added time (zero when it has none).
	AddedAt                  time.Time
	Narrator, ASIN, CoverURL string
	SeriesID, SeriesSequence *int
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
		SeriesID: intCopy(b.SeriesID), SeriesSequence: intCopy(b.SeriesSequence)}
	if t := b.EffectiveAddedAt(); t != nil {
		c.AddedAt = *t
	}
	return c
}

func carryFactsOfCore(b *database.BookCore) carryFacts {
	c := carryFacts{Narrator: strOf(b.Narrator), ASIN: strOf(b.ASIN), CoverURL: strOf(b.CoverURL),
		SeriesID: intCopy(b.SeriesID), SeriesSequence: intCopy(b.SeriesSequence)}
	if t := b.EffectiveAddedAt(); t != nil {
		c.AddedAt = *t
	}
	return c
}

// book is a stand-in row carrying just these facts, for the shared planner.
func (c carryFacts) book(id string) *database.Book {
	b := &database.Book{ID: id, SeriesID: c.SeriesID, SeriesSequence: c.SeriesSequence}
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
	// Conflicts names fields the survivor lacks and the sources disagree on.
	Conflicts []string
}

// empty reports whether the plan writes nothing.
func (p mergeCarryPlan) empty() bool {
	return p.AddedAt == nil && p.Narrator == nil && p.ASIN == nil && p.CoverURL == nil && p.SeriesID == nil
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
	// locks is the survivor's lock set; nil (plan time) locks nothing.
	locks *database.FieldLocks
}

func (e carryEnv) locked(key string) bool { return e.locks != nil && e.locks.Locked(key) }

// noCarryAuthors is the author store PlanFillEmpty is given: the author is
// never filled (see above), so it is never asked.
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

	// PlanFillEmpty also fills the author; it is never carried, so the keep
	// handed to it already has one and its author branch does not run.
	keep := *survivor
	placeholder := 0
	keep.AuthorID = &placeholder
	fills, err := dedup.PlanFillEmpty(noCarryAuthors{}, &keep, live)
	if err != nil {
		return plan, fmt.Errorf("fill-empty plan for %s: %w", survivor.ID, err)
	}
	plan.Conflicts = fills.Conflicts
	if !env.locked(database.FieldKeyNarrator) {
		plan.Narrator = fills.Values.Narrator
	}
	if !env.locked(database.FieldKeyASIN) {
		plan.ASIN = fills.Values.ASIN
	}
	if id := fills.Values.SeriesID; id != nil && !env.locked(database.FieldKeySeriesName) {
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

func hasCoverURL(b *database.Book) bool {
	return b.CoverURL != nil && strings.TrimSpace(*b.CoverURL) != ""
}

// fragCarryPlan is the carry of a no-parent row, planned from the library
// listing alone (no store read): what the preview shows, and where a conflict
// holds the row. The survivor is plan.SurvivorID.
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
	return planMergeCarry(sb.carry.book(plan.SurvivorID), sources, carryEnv{
		seriesExists: func(id int) (bool, error) { _, ok := lib.series[id]; return ok, nil },
		ownCover:     func() bool { return rootDir != "" && metadata.CoverPathForBook(rootDir, plan.SurvivorID) != "" },
	})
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
// steps made. A source that no longer exists is skipped; a survivor that does
// not is an error. A field the sources disagree on stops it before the first
// write, as a repairs.ErrChangedSincePlan (the plan holds such a row).
func carryOntoSurvivor(store OpsStore, w *repairs.Writer, rootDir, survivorID string, sourceIDs []string) (int, error) {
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
		locks:    &locks,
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
	if err == nil && plan.CoverURL != nil {
		v := plan.CoverURL
		err = step("cover_url", func(cur *database.Book) bool { return !hasCoverURL(cur) }, func(b *database.Book) { b.CoverURL = v })
	}
	return steps, err
}

func emptyStr(p *string) bool { return p == nil || *p == "" }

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
