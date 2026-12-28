// file: internal/plugins/maintenance/import_state_fixer.go
// guid: 8d3f6a21-5c47-4e90-b2a8-71e0c94d5b36

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

// importStateFixerID is the Repairs-lane id of the import-state fixer.
const importStateFixerID = "maintenance.import-library-state"

// importStateField is the book field the fixer writes, by its JSON name (the
// name the metadata history and the op journal store it under).
const importStateField = "library_state"

// Skip kinds of an import-state row.
const (
	isSkipGone       = "gone"
	isSkipRetired    = "retired"
	isSkipNotPrimary = "not_primary_version"
	isSkipHasState   = "has_state"
	isSkipBSG        = "owner_manual_battlestar_galactica"
)

// isClassStateless is the class of an applicable row: a live primary book with
// no library_state at all.
const isClassStateless = "no_state"

// isManualMarker is the title, series or path text that holds a book back as
// one the owner applies by hand. Doctor Who, Big Finish and Torchwood are held
// by the framework's own guard (repairs.GuardBooks, at plan and again at
// apply); Battlestar Galactica is not in it, so this fixer holds it itself.
const isManualMarker = "battlestar galactica"

// importStateFixer gives the books that were created with no library_state the
// state a scan gives a new row, "imported" (scanner.LibraryStateImported).
//
// WHY THESE BOOKS EXIST. POST /api/v1/import/file used to create a Book with
// no state at all (the scanner defaults one; the importer did not). A row with
// no state fails every state test, among them the one the Audiobookshelf
// surface lists by (store.ABSLibraryFilter: library_state exactly "organized"),
// and nothing ever assigns one: only an organize moves a book on from
// "imported", and an import with organize off never runs one. The importer now
// sets the state when it creates the book; this repairs the rows made before.
//
// WHAT IT DOES NOT DO. It does not make a book appear in the ABS app. "imported"
// is not "organized": the book becomes an ordinary import-state book, which the
// library's import-state views find and which library.organize (or the next
// auto-organize pass) can move on. It moves no file, reads no file and touches
// no book_file row. It is a separate fixer from maintenance.repair-library-state
// on purpose: that op writes "organized", behind an organized_file_hash
// evidence gate, and leaves a book with no state alone; this one writes the
// creation default and has no evidence to gate on, because there is none.
//
// WHICH BOOKS. Live (not trashed, not merged away), PRIMARY (the same test the
// ABS filter applies, so a version group's non-primary members, which
// maintenance.repoint-version-primary reads by their state, are left alone),
// with a nil or empty library_state. iTunes books and Doctor Who / Big Finish /
// Torchwood books are held by the framework; Battlestar Galactica books are
// held here. A held book is listed with the reason, never written.
//
// The plan is the dry run. Apply takes explicit row ids from a stored plan
// (the owner reads the count and a sample first), re-plans each, and writes one
// field through the repairs Writer as a compare-and-set, so it is journaled and
// undoable.
//
// CONCURRENCY. The plan walks the library once in memory (BookCore carries
// every field the test reads) and does a store read only for a candidate's
// series name, and candidates are the books with no state, a handful. There is
// no per-book work at library scale to spread over a pool, which is why this
// does not use registry.RunItems.
type importStateFixer struct{ p *Plugin }

func newImportStateFixer(p *Plugin) *importStateFixer { return &importStateFixer{p: p} }

var _ repairs.Fixer = (*importStateFixer)(nil)

func (f *importStateFixer) ID() string    { return importStateFixerID }
func (f *importStateFixer) Title() string { return "Fix imported books with no library state" }
func (f *importStateFixer) Description() string {
	return "Books added through the import-file call before it set a library state have no state at all, so " +
		"every state filter treats them as not organized and nothing ever moves them on. Apply sets their " +
		"state to imported, the state a scan gives a new book. It changes nothing else, moves no file and " +
		"touches no file record; it does not make a book appear in the Audiobookshelf app (only an organize " +
		"does that). Only primary books are listed as applicable. Doctor Who, Big Finish, Torchwood and " +
		"Battlestar Galactica books, and books in the iTunes library, are listed held and are not written. " +
		"Run the trial first and read the count and a sample."
}

// Meta implements repairs.Fixer.
func (f *importStateFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupImports,
		Rank:    4,
		Summary: "Gives books added by the import-file call the library state they lack.",
	}
}

// ITunesDatabaseOnly is NOT declared: the framework holds a book under the
// iTunes tree, as it does for every fixer that has not said it is safe there.

// isStateless reports whether a book carries no library state: nil, or an
// empty or blank string (the undo engine restores a *string to a pointer to
// "", which says nothing exactly as nil does).
func isStateless(state *string) bool {
	return state == nil || strings.TrimSpace(*state) == ""
}

// importStatePrimary is the ABS filter's own reading of the primary flag (a nil flag
// counts as primary), taken from the filter rather than restated so the two
// cannot drift. Retired books are decided before this is asked.
func importStatePrimary(b database.BookCore) bool {
	primary := true
	return database.BookSummaryFilter{IsPrimaryVersion: &primary}.MatchesCore(&b)
}

// isHeldAsManual reports whether any of the texts names the owner-manual
// library this fixer holds itself.
func isHeldAsManual(texts ...string) bool {
	for _, t := range texts {
		if strings.Contains(strings.ToLower(t), isManualMarker) {
			return true
		}
	}
	return false
}

// seriesNameOf reads a book's series name ("" for none).
func (f *importStateFixer) seriesNameOf(st FixerStores, b database.BookCore) (string, error) {
	if b.SeriesID == nil {
		return "", nil
	}
	store := st.OpsStore()
	s, err := store.GetSeriesByID(*b.SeriesID)
	if err != nil {
		return "", fmt.Errorf("read series %d of %s: %w", *b.SeriesID, b.ID, err)
	}
	if s == nil {
		return "", nil
	}
	return s.Name, nil
}

// Plan lists every book with no library state, applicable and held alike. It
// is the dry run: nothing is written.
func (f *importStateFixer) Plan(ctx context.Context, _ json.RawMessage, _ repairs.Reporter) ([]repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	if st == nil || st.OpsStore() == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	all, err := st.OpsStore().GetAllBooksCore(0, 0)
	if err != nil {
		return nil, fmt.Errorf("GetAllBooksCore: %w", err)
	}
	var rows []repairs.Row
	for i := range all {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !isStateless(all[i].LibraryState) {
			continue
		}
		series, err := f.seriesNameOf(st, all[i])
		if err != nil {
			r := isRow(all[i], "")
			r.Skipped, r.SkipReason, r.Reason, r.Risk = "error", err.Error(), err.Error(), repairs.RiskReview
			r.Fingerprint = isFingerprint(r, "error")
			rows = append(rows, r)
			continue
		}
		rows = append(rows, isRow(all[i], series))
	}
	return rows, nil
}

// Replan reads the book again. A book that gained a state, was retired or was
// deleted since comes back held with a different fingerprint, which the engine
// reports as changed_since_plan.
func (f *importStateFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	if st == nil || st.OpsStore() == nil {
		return repairs.Row{}, fmt.Errorf("database not initialized")
	}
	b, err := st.OpsStore().GetBookByID(planned.RowID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read book %s: %w", planned.RowID, err)
	}
	if b == nil {
		r := repairs.Row{RowID: planned.RowID, BookIDs: []string{planned.RowID}, Title: planned.Title,
			Skipped: isSkipGone, SkipReason: "the book no longer exists", Reason: "the book no longer exists", Risk: repairs.RiskLow}
		r.Fingerprint = isFingerprint(r, "gone")
		return r, nil
	}
	core := b.Core()
	series, err := f.seriesNameOf(st, core)
	if err != nil {
		return repairs.Row{}, err
	}
	return isRow(core, series), nil
}

// isRow decides one book. series is its series name ("" for none).
func isRow(b database.BookCore, series string) repairs.Row {
	state := ""
	if b.LibraryState != nil {
		state = *b.LibraryState
	}
	r := repairs.Row{RowID: b.ID, BookIDs: []string{b.ID}, Title: b.Title, Risk: repairs.RiskLow, Class: isClassStateless,
		Current:  map[string]string{importStateField: state},
		Proposed: map[string]string{importStateField: scanner.LibraryStateImported},
	}
	extra := strings.Join([]string{strconv.Quote(state), strconv.FormatBool(b.IsRetired()),
		strconv.FormatBool(importStatePrimary(b)), strconv.FormatBool(isHeldAsManual(b.Title, b.FilePath, series))}, "|")
	skip := func(kind, why string) repairs.Row {
		r.Skipped, r.SkipReason, r.Reason = kind, why, why
		r.Proposed = nil
		r.Fingerprint = isFingerprint(r, extra)
		return r
	}
	switch {
	case !isStateless(b.LibraryState):
		return skip(isSkipHasState, "the book has a library state now")
	case b.IsRetired():
		return skip(isSkipRetired, "the book was moved to the trash or merged into another book")
	case !importStatePrimary(b):
		return skip(isSkipNotPrimary, "the book is not the primary version of its group; only primary books are listed by the Audiobookshelf filter, and a non-primary book's state is read by the version-primary repair")
	case isHeldAsManual(b.Title, b.FilePath, series):
		return skip(isSkipBSG, "the book is Battlestar Galactica; the owner applies these by hand")
	}
	r.Reason = "the book was created with no library state; " + scanner.LibraryStateImported + " is the state a scan gives a new book"
	r.Evidence = []string{
		"library_state is empty",
		"the book is live and the primary version of its group",
	}
	r.Detail = &isDecision{bookID: b.ID}
	r.Fingerprint = isFingerprint(r, extra)
	return r
}

// isDecision is what Apply writes for one row.
type isDecision struct{ bookID string }

func isFingerprint(r repairs.Row, extra string) string {
	sum := sha256.Sum256([]byte(r.RowID + "\n" + r.Class + "\n" + r.Skipped + "\n" + extra))
	return hex.EncodeToString(sum[:])[:32]
}

// Writes implements repairs.Fixer: Journal (operations) beside Modify.
func (f *importStateFixer) Writes() []bookres.Resource { return []bookres.Resource{bookres.Operations} }

// Apply sets library_state to imported on a book that still has none, a
// compare-and-set inside the write lock: a state written since the plan (a scan
// stamped it, the owner organized it), a retire or a change of primary refuses
// the row as changed_since_plan and writes nothing. The metadata-history row
// Writer.Modify writes is what "undo last apply" restores; the op journal row
// below is what the op revert restores. An empty previous state is journaled
// as "", which both restore as no state.
func (f *importStateFixer) Apply(_ context.Context, w *repairs.Writer, fresh repairs.Row) error {
	d, ok := fresh.Detail.(*isDecision)
	if !ok || d == nil {
		return fmt.Errorf("%s: row %s carries no decision", importStateFixerID, fresh.RowID)
	}
	changedSince := func(why string) error {
		return fmt.Errorf("%w: book %s %s", repairs.ErrChangedSincePlan, d.bookID, why)
	}
	var prev string
	changed, err := w.Modify(d.bookID, func(b *database.Book) error {
		if !isStateless(b.LibraryState) {
			return changedSince(fmt.Sprintf("has library state %q now", *b.LibraryState))
		}
		if b.IsRetired() {
			return changedSince("was retired")
		}
		core := b.Core()
		if !importStatePrimary(core) {
			return changedSince("is no longer the primary version")
		}
		if isHeldAsManual(b.Title, b.FilePath) {
			return changedSince("is a Battlestar Galactica book")
		}
		if b.LibraryState != nil {
			prev = *b.LibraryState
		}
		state := scanner.LibraryStateImported
		b.LibraryState = &state
		return nil
	})
	if err != nil {
		return err
	}
	if !slices.Contains(changed, importStateField) {
		return fmt.Errorf("book %s: the write committed but recorded no library_state change", d.bookID)
	}
	if jerr := w.Journal(d.bookID, "metadata_update", importStateField, prev, scanner.LibraryStateImported); jerr != nil {
		return fmt.Errorf("%w: book %s given library_state imported but not journaled: %w", repairs.ErrPartiallyApplied, d.bookID, jerr)
	}
	return nil
}
