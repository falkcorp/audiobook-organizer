// file: internal/plugins/maintenance/junk_title_details.go
// guid: 59fddfc4-aa0c-4f4b-bcfa-cfb59105e9a0

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/masterlist"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// givenDetails are the field changes a person chose for one book. A bulk match
// gave some books the title, Audible number, narrator, description and cover of
// a completely different book; undoing the match does not help once its history
// is gone or later fetches wrote on top of it, so a list says what each field
// holds and what it should hold.
type givenDetails struct {
	BookID string        `json:"book_id"`
	Fields []givenDetail `json:"fields"`
}

// givenDetail is one field: From is the stored value the person saw, written as
// undo.CurrentBookField writes it, and To the value to store, "" to empty
// the field. Field is a key of givenDetailFields.
type givenDetail struct {
	Field string `json:"field"`
	From  string `json:"from"`
	To    string `json:"to"`
}

// The two listed fields that are more than one column of the book row.
const (
	// detailNarrator empties the reader credit list and narrators_json with the
	// column: players read the list first.
	detailNarrator = "narrator"
	// detailSeries is the series by name; emptying it takes the position along.
	detailSeries = "series"
)

// givenDetailField is what a details list may do with one field.
type givenDetailField struct {
	// locks are the locks that hold the field; the first is set once a value
	// is written, so a rescan cannot put the file tag's value back. An emptied
	// field is not locked: the right match has to fill it.
	locks []string
	// valid says whether a value may be stored; nil: the field can only be
	// emptied (it names a match, a file or a record a list cannot vouch for).
	valid func(string) bool
}

func anyText(s string) bool { return strings.TrimSpace(s) == s }

func validYear(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n > 0 && strconv.Itoa(n) == s
}

func identifier(check func(string) (string, bool)) func(string) bool {
	return func(s string) bool { c, ok := check(s); return ok && c == s }
}

// givenDetailFields is every field a list may change. All but detailSeries are
// JSON names of the book row, read and written by the revert's own functions
// (undo.CurrentBookField, undo.RestoreBookField), so a list cannot make a change
// the revert does not know. The narrator goes through its credits row.
// audible_runtime_min decides which files of a doubled book play
// (database.OwnFolderFiles), so a list should name it only on purpose.
var givenDetailFields = map[string]givenDetailField{
	"title": {locks: []string{database.FieldKeyTitle}, valid: func(s string) bool {
		return s != "" && anyText(s) && metadata.ClassifyJunkTitle(s) == metadata.JunkNone
	}},
	"publisher":              {locks: []string{database.FieldKeyPublisher}, valid: anyText},
	"language":               {locks: []string{database.FieldKeyLanguage}, valid: anyText},
	"genre":                  {locks: []string{database.FieldKeyGenre}, valid: anyText},
	"description":            {locks: []string{database.FieldKeyDescription}, valid: anyText},
	"edition":                {valid: anyText},
	"print_year":             {valid: validYear},
	"audiobook_release_year": {locks: []string{database.FieldKeyAudiobookReleaseYear}, valid: validYear},
	"asin":                   {locks: []string{database.FieldKeyASIN}, valid: identifier(masterlist.ValidASIN)},
	"isbn10":                 {locks: []string{database.FieldKeyISBN10}, valid: identifier(masterlist.ValidISBN10)},
	"isbn13":                 {locks: []string{database.FieldKeyISBN13}, valid: identifier(masterlist.ValidISBN13)},

	detailNarrator:               {locks: []string{database.FieldKeyNarrator}},
	detailSeries:                 {locks: []string{database.FieldKeySeriesName, database.FieldKeySeriesPosition}},
	"cover_url":                  {locks: []string{database.FieldKeyCoverURL}},
	"open_library_id":            {},
	"hardcover_id":               {},
	"google_books_id":            {},
	"metadata_source":            {},
	"metadata_source_hash":       {},
	"metadata_review_status":     {},
	"audible_runtime_min":        {},
	"audible_rating_overall":     {},
	"audible_rating_performance": {},
	"audible_rating_story":       {},
	"audible_rating_count":       {},
	"audible_num_reviews":        {},
	"google_rating_average":      {},
	"google_rating_count":        {},
}

// parseGivenDetails returns the given field changes in list order, nil when the
// params name none.
func parseGivenDetails(raw json.RawMessage) ([]givenDetails, error) {
	if s := strings.TrimSpace(string(raw)); s == "" || s == "null" {
		return nil, nil
	}
	var p junkTitleParams
	if err := decodeStrictParams(raw, &p); err != nil {
		return nil, fmt.Errorf("%s: %w", junkTitlesFixerID, err)
	}
	if len(p.Details) > 0 && len(p.Titles)+len(p.Chapters) > 0 {
		return nil, fmt.Errorf("%s: give details alone, not with titles or chapters", junkTitlesFixerID)
	}
	books := map[string]bool{}
	for i, g := range p.Details {
		if g.BookID == "" || len(g.Fields) == 0 {
			return nil, fmt.Errorf("%s: details[%d] needs book_id and fields", junkTitlesFixerID, i)
		}
		if books[g.BookID] {
			return nil, fmt.Errorf("%s: book %s is listed twice", junkTitlesFixerID, g.BookID)
		}
		books[g.BookID] = true
		fields := map[string]bool{}
		for _, d := range g.Fields {
			spec, ok := givenDetailFields[d.Field]
			switch {
			case !ok:
				return nil, fmt.Errorf("%s: book %s: %q is not a field a list can change", junkTitlesFixerID, g.BookID, d.Field)
			case fields[d.Field]:
				return nil, fmt.Errorf("%s: book %s: %s is listed twice", junkTitlesFixerID, g.BookID, d.Field)
			case d.From == d.To:
				return nil, fmt.Errorf("%s: book %s: %s already is %q", junkTitlesFixerID, g.BookID, d.Field, d.To)
			case d.To != "" && spec.valid == nil:
				return nil, fmt.Errorf("%s: book %s: %s can only be emptied", junkTitlesFixerID, g.BookID, d.Field)
			case (d.To != "" || d.Field == "title") && !spec.valid(d.To):
				return nil, fmt.Errorf("%s: book %s: %q is not a value for %s", junkTitlesFixerID, g.BookID, d.To, d.Field)
			}
			fields[d.Field] = true
		}
	}
	return p.Details, nil
}

// planGivenDetails builds one row per listed book, in list order. A list is
// what a person can read, so the reads are a plain loop.
func (f *junkTitleFixer) planGivenDetails(ctx context.Context, given []givenDetails) ([]repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	rows := make([]repairs.Row, 0, len(given))
	for _, g := range given {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r, err := f.evaluateGivenDetails(st, g)
		if err != nil {
			r = repairs.Row{RowID: g.BookID, BookIDs: []string{g.BookID},
				Skipped: "error", SkipReason: err.Error(), Reason: err.Error(), Risk: repairs.RiskReview}
			r.Fingerprint = junkFingerprint(r, "")
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// givenDetailsWrite is one book's changes as Apply makes them.
type givenDetailsWrite struct {
	left []givenDetail
	// seriesID and seriesSeq are the link a listed series is read from.
	seriesID, seriesSeq *int
	// credits is the credit state a listed narrator is read from, nil when no
	// narrator is listed.
	credits *undo.CreditsBackfillState
}

// evaluateGivenDetails decides one listed book: all its listed fields or none.
// Each must hold the value the person saw, or already the new one, and carry no
// lock.
func (f *junkTitleFixer) evaluateGivenDetails(st FixerStores, g givenDetails) (repairs.Row, error) {
	store := st.OpsStore()
	if store == nil {
		return repairs.Row{}, fmt.Errorf("database not initialized")
	}
	r := repairs.Row{RowID: g.BookID, BookIDs: []string{g.BookID}, Risk: repairs.RiskLow}
	skip := func(kind, why string) (repairs.Row, error) {
		r.Skipped, r.SkipReason, r.Reason, r.Risk = kind, why, why, repairs.RiskReview
		r.Fingerprint = junkFingerprint(r, why)
		return r, nil
	}
	b, err := store.GetBookByID(g.BookID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read book %s: %w", g.BookID, err)
	}
	if b == nil || b.IsRetired() {
		return skip(junkSkipGone, "the book no longer exists")
	}
	r.Title = b.Title
	states, err := store.GetMetadataFieldStates(b.ID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read field states of %s: %w", b.ID, err)
	}
	if why := legacyStateUnreadable(store, b.ID, states); why != "" {
		return skip(junkSkipNeedsManual, why)
	}
	locks, err := database.LoadFieldLocks(store, b.ID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read field locks of %s: %w", b.ID, err)
	}

	w := &givenDetailsWrite{}
	r.Current, r.Proposed = map[string]string{}, map[string]string{}
	for _, d := range g.Fields {
		r.Current[d.Field], r.Proposed[d.Field] = d.From, d.To
		cur, done := "", false
		switch d.Field {
		case detailSeries:
			w.seriesID, w.seriesSeq = b.SeriesID, b.SeriesSequence
			if b.SeriesID != nil {
				s, serr := store.GetSeriesByID(*b.SeriesID)
				if serr != nil {
					return repairs.Row{}, fmt.Errorf("read series %d: %w", *b.SeriesID, serr)
				}
				if s != nil {
					cur = s.Name
				}
			}
			done = b.SeriesID == nil && b.SeriesSequence == nil
		case detailNarrator:
			authors, aerr := store.GetBookAuthors(b.ID)
			if aerr != nil {
				return repairs.Row{}, fmt.Errorf("read the authors of %s: %w", b.ID, aerr)
			}
			readers, nerr := store.GetBookNarrators(b.ID)
			if nerr != nil {
				return repairs.Row{}, fmt.Errorf("read the narrators of %s: %w", b.ID, nerr)
			}
			credits := undo.CreditsBackfillStateOf(b, authors, readers)
			w.credits = &credits
			if b.Narrator != nil {
				cur = *b.Narrator
			}
			done = cur == "" && len(readers) == 0 && b.NarratorsJSON == nil
		default:
			if cur, err = undo.CurrentBookField(b, d.Field); err != nil {
				return repairs.Row{}, err
			}
			done = cur == d.To
		}
		if done {
			continue
		}
		if cur != d.From {
			return skip(junkSkipTitleMoved, fmt.Sprintf("%s is now %q, not %q", d.Field, cur, d.From))
		}
		for _, key := range givenDetailFields[d.Field].locks {
			switch {
			case locks.RepairLocked(key):
				return skip(junkSkipRepairLocked, fmt.Sprintf("the %s is locked by a repair; revert that operation first to rewrite it", d.Field))
			case locks.Locked(key):
				return skip(junkSkipUserLocked, fmt.Sprintf("the %s carries a user override; it is never rewritten", d.Field))
			}
		}
		w.left = append(w.left, d)
	}
	if len(w.left) == 0 {
		return skip(junkSkipNotJunk, "every listed field already has its value")
	}
	list, err := json.Marshal(g.Fields)
	if err != nil {
		return repairs.Row{}, err
	}
	r.Reason = fmt.Sprintf("%d fields given by a person", len(g.Fields))
	r.Detail = &junkDecision{bookID: b.ID, details: w}
	r.Fingerprint = junkFingerprint(r, "details\n"+string(list))
	return r, nil
}

// change makes the listed changes on the row cur, the narrator aside, while
// every one of them still holds what was planned and carries no lock.
func (g *givenDetailsWrite) change(store OpsStore, bookID string, cur *database.Book) error {
	locked, err := database.LockedUserFields(store, bookID)
	if err != nil {
		return fmt.Errorf("read field locks of %s: %w", bookID, err)
	}
	for _, c := range g.left {
		for _, key := range givenDetailFields[c.Field].locks {
			if locked[key] {
				return fmt.Errorf("%w: the %s is now locked", repairs.ErrChangedSincePlan, c.Field)
			}
		}
		switch c.Field {
		case detailNarrator: // applyGivenDetails' credits write
		case detailSeries:
			if !sameIntPtr(cur.SeriesID, g.seriesID) || !sameIntPtr(cur.SeriesSequence, g.seriesSeq) {
				return fmt.Errorf("%w: the series or position moved", repairs.ErrChangedSincePlan)
			}
			cur.SeriesID, cur.SeriesSequence = nil, nil
		default:
			now, rerr := undo.CurrentBookField(cur, c.Field)
			if rerr != nil {
				return rerr
			}
			if now != c.From {
				return fmt.Errorf("%w: %s is now %q", repairs.ErrChangedSincePlan, c.Field, now)
			}
			if serr := undo.RestoreBookField(cur, c.Field, c.To); serr != nil {
				return serr
			}
		}
	}
	return nil
}

// applyGivenDetails makes a book's listed changes in one write, journaled
// together, then locks the fields that got a value. The database only: no tag,
// no file, no rename, and no mark that would queue a write-back. Nothing is
// merged; an emptied metadata_source_hash only takes the book out of the group
// a later apply would merge.
func applyGivenDetails(w *repairs.Writer, store OpsStore, d *junkDecision) error {
	g := d.details
	var steps []repairs.BookStep
	step := func(field, from, to string) {
		if from != to {
			steps = append(steps, repairs.BookStep{BookID: d.bookID,
				Entry: repairs.UndoEntry{ChangeType: "metadata_update", Field: field, Old: from, New: to}})
		}
	}
	narrator := false
	var lock []string
	for _, c := range g.left {
		switch c.Field {
		case detailNarrator:
			narrator = true
		case detailSeries:
			step("series_id", intPtrString(g.seriesID), "")
			step("series_sequence", intPtrString(g.seriesSeq), "")
		default:
			step(c.Field, c.From, c.To)
		}
		if spec := givenDetailFields[c.Field]; c.To != "" && len(spec.locks) > 0 {
			lock = append(lock, spec.locks[0])
		}
	}
	write := func() ([]bool, error) {
		var err error
		if narrator {
			_, err = w.ModifyBookAndCredits(d.bookID, func(cur *database.Book, credits *database.BookCreditsEdit) (repairs.UndoEntry, error) {
				if lerr := repairs.CheckLive(cur); lerr != nil {
					return repairs.UndoEntry{}, lerr
				}
				if now := undo.CreditsBackfillStateOf(cur, credits.Authors, credits.Narrators); !undo.SameCreditsBackfillState(now, *g.credits) {
					return repairs.UndoEntry{}, fmt.Errorf("%w: the credits moved", repairs.ErrChangedSincePlan)
				}
				if cerr := g.change(store, d.bookID, cur); cerr != nil {
					return repairs.UndoEntry{}, cerr
				}
				cur.Narrator, cur.NarratorsJSON, credits.Narrators = nil, nil, nil
				return emptiedNarratorEntry(*g.credits)
			})
		} else {
			_, err = w.ModifyLive(d.bookID, func(cur *database.Book) error { return g.change(store, d.bookID, cur) })
		}
		if err != nil {
			return nil, err
		}
		return slices.Repeat([]bool{true}, len(steps)), nil
	}
	if len(steps) == 0 {
		if _, err := write(); err != nil {
			return err
		}
	} else if err := w.JournalSteps(steps, write); err != nil {
		return err
	}
	if err := w.LockFields(d.bookID, lock...); err != nil {
		return fmt.Errorf("%w: book %s written but not locked: %w", repairs.ErrPartiallyApplied, d.bookID, err)
	}
	return nil
}

// emptiedNarratorEntry is the undo row of taking every reader off a book whose
// credits were before. It has the credits backfill's type, whose revert puts
// the column, narrators_json and the credit lists back together.
func emptiedNarratorEntry(before undo.CreditsBackfillState) (repairs.UndoEntry, error) {
	after := before
	after.Narrator, after.NarratorsJSON, after.Narrators = nil, nil, nil
	old, err := json.Marshal(before)
	if err != nil {
		return repairs.UndoEntry{}, err
	}
	next, err := json.Marshal(undo.CreditsBackfillWrite{After: after.Canonical(), Classes: []string{"given_details"}})
	if err != nil {
		return repairs.UndoEntry{}, err
	}
	return repairs.UndoEntry{ChangeType: undo.ChangeTypeCreditsBackfill, Field: "book_credits", Old: string(old), New: string(next)}, nil
}
