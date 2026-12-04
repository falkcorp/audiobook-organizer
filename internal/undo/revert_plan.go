// file: internal/undo/revert_plan.go
// version: 1.14.0
// guid: 7c3e9a51-2f84-4b6d-a0e7-5d1c8b4f2e96
// last-edited: 2026-11-18

package undo

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// RevertPlan is the order an operation revert (audiobooks.RevertService)
// processes its rows in, and the gate that holds back the rows of a retired
// book. PreflightUndoConflictsFromChanges walks the same plan, so its prediction of which
// rows are refused matches the revert's.
//
// Rows are processed newest first, except that every row of a retired book
// (its soft-delete, primary demote, merged-into, cleared path, moved external
// ids and followed user state) waits until every row of the operation that
// moved or repointed that book's file elsewhere has been reverted, and is
// refused if one of those was not: restoring the book would leave two live
// books owning one file, and restoring only its path, ids or progress onto a
// book that stays retired hands them to the purge (which deletes a purged
// book's file_path and tombstones its ids). Once one row of a retired book is
// refused that way, or its soft-delete fails, its remaining rows are refused
// too. Within each book its soft-delete row goes first (softDeleteFirst), so
// "remaining" is every other row of the book, including rows journaled after
// the soft-delete.
type RevertPlan struct {
	// Order is every row, in the order the revert processes them.
	Order []*database.OperationChange
	// Stamps are the soft-delete stamps the operation journaled, for
	// CheckSoftDeleteCurrent.
	Stamps SoftDeleteStamps

	deps        map[string][]string
	depIDs      map[string]bool
	restored    map[string]bool
	refusedBook map[string]bool
	// handedOff: books whose version group this operation handed to another
	// member after retiring them (a ChangeTypeBookPrimaryHandoff row, see
	// NoteHandOffs).
	handedOff map[string]bool
	// demoted: books this operation journaled a primary demote for
	// (NoteHandOffs), reverted or not.
	demoted map[string]bool
	// fieldLocks: this operation's ChangeTypeFieldLock rows by book and
	// field, every one of them (reverted or not), for CheckPairedFieldLock.
	fieldLocks map[string][]*database.OperationChange
	// seriesLinks: this operation's series_id metadata_update row per book
	// (the newest, voided ones left out), for the series_sequence pairing
	// (SeriesLinkOf).
	seriesLinks map[string]*database.OperationChange
	// seriesLinksInto: this operation's series_id rows that move a book into a
	// series, by the series id they name as NewValue (decimal), every row
	// whether reverted or not and the voided ones left out
	// (OwedSeriesLinksInto).
	seriesLinksInto map[string][]*database.OperationChange
	// refusedAuthor: authors whose merge/reclassify delete row was refused, so
	// the author is not coming back and none of its credits can go back onto it
	// (Gate refuses them). A delete row that restored the author but not every
	// alias (*AuthorPartlyRestoredError) does not count: the author is live.
	refusedAuthor map[int]bool
	// restoredSeries: series a series_row_delete row recorded restored is
	// predicted to have brought back (SeriesView). The revert runs newest first,
	// so the books' series_id rows, older than the delete, find the series live
	// again; the store still shows it deleted until then, which is what a
	// preflight reads.
	restoredSeries map[int]bool
	// primaries: the primary AuthorID each book is predicted to carry once the
	// rows recorded restored so far are reverted (a credits move or id repoint
	// that changed it puts back its before value). Rows run newest-first, so an
	// older row of the same book reads the primary a newer row restores, not
	// the one stored now (PredictedPrimary).
	primaries map[string]*int
	// newerMain maps the id of an older main list row of a retire (collection
	// or playlist row) to the newest live main row of the same retire: the same
	// operation, retired book, survivor and list. A resumed carry journals a
	// second pair for one retire, and only the newest row speaks for it
	// (Gate).
	newerMain map[string]*database.OperationChange
	// unrestored: rows whose revert was recorded as not done (Record with an
	// error), refusals and failures alike.
	unrestored map[string]bool
	// heldAfter: where a retired version is predicted to be held once the
	// rehome rows recorded restored so far are reverted (RehomeHolder). Rows
	// run newest-first, so a retire row of the same version reads the holder
	// the newer rehomes put it back on, not the one the store shows now.
	heldAfter map[string]string
	// shellRetires: for each shell, the ids of the (non-voided) book_file_retire
	// rows in rows that moved one of its files into a holder's version. The
	// shell's hand-back rows (external_id_reassign back to it, book_merged_into
	// on it) wait for every one of them (handBackRow) and are refused unless
	// each was Recorded restored (Gate): the id and the link go back to a shell
	// only together with its files, never alone.
	shellRetires map[string][]string
	// retiredInto: the retired versions a non-voided book_file_retire row of
	// the operation moved a row into, reverted or not (NoteRetiredInto).
	retiredInto map[string]bool
}

// PlanRevert orders rows (an operation's not-yet-reverted restorable rows, in
// journal order). files reads a book's book_file rows; nil skips the repoint
// dependencies (a preflight store that cannot read them), keeping the
// book_file_reassign ones.
func PlanRevert(rows []*database.OperationChange, files func(bookID string) ([]database.BookFile, error)) (*RevertPlan, error) {
	deps, err := RetireDependents(rows, files)
	if err != nil {
		return nil, err
	}
	p := &RevertPlan{Stamps: OpSoftDeleteStamps(rows), deps: deps, depIDs: map[string]bool{},
		restored: map[string]bool{}, refusedBook: map[string]bool{}, handedOff: map[string]bool{}, demoted: map[string]bool{},
		fieldLocks: map[string][]*database.OperationChange{}, seriesLinks: map[string]*database.OperationChange{}, seriesLinksInto: map[string][]*database.OperationChange{},
		refusedAuthor: map[int]bool{}, restoredSeries: map[int]bool{}, primaries: map[string]*int{},
		newerMain: newerMainRows(rows), unrestored: map[string]bool{}, heldAfter: map[string]string{},
		shellRetires: map[string][]string{}, retiredInto: map[string]bool{}}
	for _, c := range rows {
		if shell, ok := retireRowShell(c); ok {
			p.shellRetires[shell] = append(p.shellRetires[shell], c.ID)
		}
	}
	for _, ids := range deps {
		for _, id := range ids {
			p.depIDs[id] = true
		}
	}
	// handBack: the external-id and merged-into rows that give a retired shell
	// back what the retire moved off it. The fixer journals the retire rows
	// BEFORE them, so newest-first would revert them first and let them succeed
	// when the retire rows then fail; they run last instead, once every retire
	// row of their shell has had its turn (Gate refuses them if one did not
	// restore). A shell the operation soft-deleted has its rows in deferred,
	// already after its retire rows and gated on them, and stays there.
	var deferred, handBack []*database.OperationChange
	for _, c := range slices.Backward(rows) {
		switch {
		case p.retiredRow(c):
			deferred = append(deferred, c)
		case p.handBackRow(c):
			handBack = append(handBack, c)
		default:
			p.Order = append(p.Order, c)
		}
	}
	p.Order = append(softDeleteFirst(p.Order), softDeleteFirst(deferred)...)
	p.Order = append(p.Order, handBack...)
	return p, nil
}

// softDeleteFirst moves each book's newest soft-delete row ahead of every
// other row of that book in list, keeping everything else in place. A row
// journaled AFTER a book's soft-delete (fs-regroup-xml's external-id moves
// off the shell, a hand-off note) was otherwise reverted before it, so a
// soft-delete revert that then failed could not refuse it (Gate): its
// change landed on a book that stayed retired.
func softDeleteFirst(list []*database.OperationChange) []*database.OperationChange {
	first := map[string]*database.OperationChange{}
	for _, c := range list {
		if c.ChangeType == ChangeTypeBookSoftDelete {
			if _, ok := first[c.BookID]; !ok {
				first[c.BookID] = c
			}
		}
	}
	if len(first) == 0 {
		return list
	}
	out := make([]*database.OperationChange, 0, len(list))
	emitted := map[string]bool{}
	for _, c := range list {
		sd, ok := first[c.BookID]
		if !ok {
			out = append(out, c)
			continue
		}
		if !emitted[c.BookID] {
			emitted[c.BookID] = true
			out = append(out, sd)
		}
		if c != sd {
			out = append(out, c)
		}
	}
	return out
}

// handBackShell is the shell a row hands back to: the book whose merged-into
// link a book_merged_into row clears, or the book (OldValue) an
// external_id_reassign row gives the id back to.
func handBackShell(c *database.OperationChange) (string, bool) {
	switch c.ChangeType {
	case ChangeTypeBookMergedInto:
		return c.BookID, c.BookID != ""
	case ChangeTypeExternalIDReassign:
		return c.OldValue, c.OldValue != ""
	}
	return "", false
}

// handBackRow reports whether c hands an id or a link back to a shell this
// operation also retires files of.
func (p *RevertPlan) handBackRow(c *database.OperationChange) bool {
	shell, ok := handBackShell(c)
	return ok && len(p.shellRetires[shell]) > 0
}

func (p *RevertPlan) retiredRow(c *database.OperationChange) bool {
	_, ok := p.deps[c.BookID]
	return ok && !p.depIDs[c.ID]
}

// Gate returns the ReasonDependentNotReverted refusal of a retired book's row
// whose dependencies were not all reverted (or whose book was already
// refused), or nil. Call it for each row of Order in turn, before reverting.
//
// A book whose soft-delete revert failed (Record) refuses EVERY later row of
// it, not only those of a book with file dependencies: a retire that moved
// no book_file row (the duplicate-copies retire journals none) otherwise
// restored its merged-into pointer, path and ids onto a book that stayed
// retired, and the demote revert ran against the wrong group state.
func (p *RevertPlan) Gate(c *database.OperationChange) error {
	if newer := p.newerMain[c.ID]; newer != nil && p.unrestored[newer.ID] {
		// A newer record of the same retire (a resumed carry journals a second
		// pair) was not restored. This older record was written against a
		// different list than the one now: applied alone it would swap the
		// survivor out of whatever slot it holds, a survivor the owner may have
		// listed by hand since. It is left standing, and said so: the retry,
		// once the newer record is restored, finds the book listed.
		return &ReferentError{Reason: ReasonDependentNotReverted,
			Detail: fmt.Sprintf("change %s (the newest record of this retire of book %s into %s) was not restored, so this older record of the same retire is left standing, not applied", newer.ID, c.BookID, c.NewValue)}
	}
	if from, ok := creditsFromAuthor(c); ok && p.refusedAuthor[from] {
		return &ReferentError{Reason: ReasonDependentNotReverted,
			Detail: fmt.Sprintf("author %d was not restored, so its credit on book %s is not either", from, c.BookID)}
	}
	if shell, ok := handBackShell(c); ok {
		// All or nothing for a shell: its id and link go back only when every
		// file the operation retired off it is back (a retire row that fails,
		// say because a later operation re-homed its version, leaves the files
		// retired, and a shell given its id and link alone would look live and
		// own nothing).
		for _, id := range p.shellRetires[shell] {
			if !p.restored[id] {
				return &ReferentError{Reason: ReasonDependentNotReverted,
					Detail: fmt.Sprintf("change %s (the retire of a file of book %s) was not restored, so book %s keeps its files retired and is not given its %s back",
						id, shell, shell, handBackNoun(c))}
			}
		}
	}
	if !p.retiredRow(c) {
		if p.refusedBook[c.BookID] {
			return &ReferentError{Reason: ReasonDependentNotReverted,
				Detail: fmt.Sprintf("book %s was not restored, so its %s change is not either", c.BookID, c.ChangeType)}
		}
		return nil
	}
	var err error
	for _, id := range p.deps[c.BookID] {
		if !p.restored[id] {
			err = &ReferentError{Reason: ReasonDependentNotReverted,
				Detail: fmt.Sprintf("change %s (the file of book %s moved or repointed elsewhere) was not reverted; book %s stays retired", id, c.BookID, c.BookID)}
			break
		}
	}
	if err == nil && p.refusedBook[c.BookID] {
		err = &ReferentError{Reason: ReasonDependentNotReverted,
			Detail: fmt.Sprintf("book %s was not restored, so its %s change is not either", c.BookID, c.ChangeType)}
	}
	if err != nil {
		p.refusedBook[c.BookID] = true
	}
	return err
}

func handBackNoun(c *database.OperationChange) string {
	if c.ChangeType == ChangeTypeBookMergedInto {
		return "merged-into link"
	}
	return "external id"
}

// Record notes a row's outcome: err nil is restored (ErrAlreadyRestored
// included).
func (p *RevertPlan) Record(c *database.OperationChange, err error) {
	if err != nil {
		p.unrestored[c.ID] = true
	}
	if err == nil {
		p.restored[c.ID] = true
		if c.ChangeType == ChangeTypeSeriesRowDelete && c.SeriesID != nil {
			p.restoredSeries[*c.SeriesID] = true
		}
		if before, ok := primaryRestoredBy(c); ok {
			p.primaries[c.BookID] = before
		}
		if c.ChangeType == ChangeTypeRetiredVersionRehome {
			if id, ok := BookVersionIDFromField(c.FieldName); ok {
				p.heldAfter[id] = c.OldValue
			}
		}
		return
	}
	var partly *AuthorPartlyRestoredError
	if id, ok := deletedAuthor(c); ok && !errors.As(err, &partly) {
		p.refusedAuthor[id] = true
	}
	if c.ChangeType == ChangeTypeBookSoftDelete {
		p.refusedBook[c.BookID] = true
	}
}

// RehomeHolder is the holder of retired version versionID once every rehome
// row recorded restored so far has been reverted (Record), and whether any
// has. A rehome revert moves the version's file rows with it, so the revert's
// later rows (the version's file retires, its creation) find them back on the
// holder; the store still shows them on the holder the rehome moved them to
// until then, which is what a preflight reads. A nil plan has none.
func (p *RevertPlan) RehomeHolder(versionID string) (string, bool) {
	if p == nil {
		return "", false
	}
	h, ok := p.heldAfter[versionID]
	return h, ok
}

// newerMainRows maps each older main list row (collection or playlist) of a
// retire in rows to the newest live main row of the same retire (operation,
// retired book, survivor, field), by the journal's order (latestRow). A retire
// with one row has no entry.
func newerMainRows(rows []*database.OperationChange) map[string]*database.OperationChange {
	groups := map[string][]*database.OperationChange{}
	for _, c := range rows {
		if c.ChangeType != ChangeTypeUserContentFollow || c.Voided {
			continue
		}
		if kind, _, ok := UserContentFromField(c.FieldName); !ok || (kind != UserContentCollection && kind != UserContentPlaylist) {
			continue
		}
		k := retireKey(c.OperationID, c.BookID, c.NewValue) + "\x00" + c.FieldName
		groups[k] = append(groups[k], c)
	}
	out := map[string]*database.OperationChange{}
	for _, g := range groups {
		if len(g) < 2 {
			continue
		}
		var latest *database.OperationChange
		for _, c := range g {
			latest = latestRow(latest, c)
		}
		for _, c := range g {
			if c != latest {
				out[c.ID] = latest
			}
		}
	}
	return out
}

// NoteHandOffs takes every row of the operation, reverted or not, and notes
// the books it has a ChangeTypeBookPrimaryHandoff row for (and the field-lock
// and series_id rows the paired checks read). It reads every row, not Order.
func (p *RevertPlan) NoteHandOffs(all []*database.OperationChange) {
	for _, c := range all {
		switch c.ChangeType {
		case ChangeTypeBookPrimaryHandoff:
			p.handedOff[c.BookID] = true
		case ChangeTypeBookPrimaryDemote:
			p.demoted[c.BookID] = true
		case ChangeTypeFieldLock:
			if !c.Voided {
				k := c.BookID + "\x00" + c.FieldName
				p.fieldLocks[k] = append(p.fieldLocks[k], c)
			}
		case "metadata_update":
			if c.FieldName == "series_id" && !c.Voided {
				p.seriesLinks[c.BookID] = c
				if c.NewValue != "" && c.NewValue != c.OldValue {
					p.seriesLinksInto[c.NewValue] = append(p.seriesLinksInto[c.NewValue], c)
				}
			}
		}
	}
}

// NoteRetiredInto takes every row of the operation, reverted or not, and notes
// the retired versions it has a non-voided ChangeTypeBookFileRetire row for. A
// voided row describes a write that never happened. It reads every row, not
// Order: a revert cut off after it un-retired the rows (and marked them) must
// still see that the operation retired into the version.
func (p *RevertPlan) NoteRetiredInto(all []*database.OperationChange) {
	for _, c := range all {
		if c.ChangeType != ChangeTypeBookFileRetire || c.Voided {
			continue
		}
		// A row whose place does not parse is not noted; the revert refuses an
		// operation holding one (RetireRevertBlock) before it gets here.
		if to, err := DecodeRetirePlace(c.NewValue); err == nil && to.VersionID != "" {
			p.retiredInto[to.VersionID] = true
		}
	}
}

// RetiredInto reports whether the operation retired book_file rows into the
// retired version versionID (NoteRetiredInto). A version the operation created
// but never moved a row into (a run cut off between the two) was never in force
// as a retire, and reverting it is not the undo of an applied retire. A nil
// plan (a row reverted alone) knows nothing of the operation and says no.
func (p *RevertPlan) RetiredInto(versionID string) bool {
	return p != nil && p.retiredInto[versionID]
}

// SeriesLinkOf returns this operation's series_id row for c's book, or nil
// (NoteHandOffs collects them from every row of the operation).
func (p *RevertPlan) SeriesLinkOf(c *database.OperationChange) *database.OperationChange {
	if p == nil {
		return nil
	}
	return p.seriesLinks[c.BookID]
}

// OwedSeriesLinksInto returns this operation's own series_id rows that moved a
// book into series id and are not restored: not marked reverted by an earlier
// run and not recorded restored in this one (Record), whether they failed, were
// refused or have not run yet. While one is owed, the book it moved is still in
// the series for the operation's own reason, so the series is not somebody
// else's to keep (the revert of the row that created it). A nil plan has none
// (NoteHandOffs collects the rows from every row of the operation).
func (p *RevertPlan) OwedSeriesLinksInto(id int) []*database.OperationChange {
	if p == nil {
		return nil
	}
	var owed []*database.OperationChange
	for _, c := range p.seriesLinksInto[strconv.Itoa(id)] {
		if c.RevertedAt == nil && !p.restored[c.ID] {
			owed = append(owed, c)
		}
	}
	return owed
}

// FieldLocksOf returns this operation's field-lock rows for c's book and
// field (NoteHandOffs collects them from every row of the operation).
func (p *RevertPlan) FieldLocksOf(c *database.OperationChange) []*database.OperationChange {
	if p == nil {
		return nil
	}
	return p.fieldLocks[c.BookID+"\x00"+c.FieldName]
}

// ChangedPrimary reports whether this operation journaled a primary demote
// or a hand-off for bookID: evidence it set out to change the primary of the
// book's version group, so its revert may settle that group.
func (p *RevertPlan) ChangedPrimary(bookID string) bool {
	return p.handedOff[bookID] || p.demoted[bookID]
}

// RetireDependents maps each book a soft-delete row of rows restores to the
// ids of the rows (in rows) that moved one of its book_file rows onto another
// book (book_file_reassign with OldValue == the book), retired one of its rows
// into a holder's version (book_file_retire naming the book as the shell) or
// repointed another
// book's row at one of its files (book_file_repoint_location whose new path is
// one of the book's row paths). Only books with at least one such row are
// listed. files nil skips the repoint rows.
func RetireDependents(rows []*database.OperationChange, files func(bookID string) ([]database.BookFile, error)) (map[string][]string, error) {
	retired := map[string]bool{}
	for _, c := range rows {
		if c.ChangeType == ChangeTypeBookSoftDelete {
			retired[c.BookID] = true
		}
	}
	out := map[string][]string{}
	if len(retired) == 0 {
		return out, nil
	}
	repointedTo := map[string][]string{} // new path -> repoint row ids
	for _, c := range rows {
		switch c.ChangeType {
		case ChangeTypeBookFileReassign:
			if retired[c.OldValue] && c.OldValue != c.BookID {
				out[c.OldValue] = append(out[c.OldValue], c.ID)
			}
		case database.ChangeTypeBookFileRepoint:
			if to, err := database.DecodeBookFileLocation(c.NewValue); err == nil {
				repointedTo[to.Path] = append(repointedTo[to.Path], c.ID)
			}
		case ChangeTypeBookFileRetire:
			// A retire re-keyed the shell's row under the holder: the shell is
			// not restored until the row is back (and the revert's shell
			// pre-pass has made the shell present for that).
			if r, err := DecodeBookFileRetire(c); err == nil && retired[r.Shell] {
				out[r.Shell] = append(out[r.Shell], c.ID)
			}
		}
	}
	if len(repointedTo) == 0 || files == nil {
		return out, nil
	}
	ids := make([]string, 0, len(retired))
	for id := range retired {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		fs, err := files(id)
		if err != nil {
			// Fail closed: without the book's rows the order cannot be proven.
			return nil, fmt.Errorf("read book_file rows of %s to order the revert: %w", id, err)
		}
		for _, f := range fs {
			if rowIDs, ok := repointedTo[f.FilePath]; ok {
				for _, rid := range rowIDs {
					if !slices.Contains(out[id], rid) {
						out[id] = append(out[id], rid)
					}
				}
			}
		}
	}
	return out, nil
}

// creditsFromAuthor is the author an author_merge_credits /
// author_reclassify_credits row moved the credit off, which its revert puts the
// credit back onto. An unparsable row reports false (its own revert refuses it).
func creditsFromAuthor(c *database.OperationChange) (int, bool) {
	if c.ChangeType != ChangeTypeAuthorMergeCredits && c.ChangeType != ChangeTypeAuthorReclassifyCredits {
		return 0, false
	}
	_, move, err := decodeCreditsMove(c)
	if err != nil {
		return 0, false
	}
	return move.FromAuthorID, true
}

// PredictedPrimary is the primary AuthorID bookID carries once the rows
// recorded restored so far are reverted, when one of them changed it; ok false
// means none did and the stored primary stands. The preflight of an older row
// that compare-and-sets the primary checks against this: author-id-repair's
// phase (a) repoints a dangling primary onto an author its phase (b) then
// merges away, and the newer merge row's revert puts the phase (a) value back
// before the older repoint row runs.
func (p *RevertPlan) PredictedPrimary(bookID string) (*int, bool) {
	v, ok := p.primaries[bookID]
	return v, ok
}

// primaryRestoredBy is the primary AuthorID reverting c writes back, for the
// rows that change a book's primary: an author merge/reclassify credits move
// that repointed it, a merge carry that gave a survivor its author, and an
// author_id_repoint.
func primaryRestoredBy(c *database.OperationChange) (*int, bool) {
	switch c.ChangeType {
	case ChangeTypeAuthorMergeCredits, ChangeTypeAuthorReclassifyCredits:
		snap, move, err := decodeCreditsMove(c)
		if err != nil || !move.PrimaryChanged {
			return nil, false
		}
		return snap.AuthorID, true
	case ChangeTypeMergeCarryAuthor:
		snap, _, err := DecodeMergeCarryAuthor(c)
		if err != nil {
			return nil, false
		}
		return snap.AuthorID, true
	case ChangeTypeAuthorIDRepoint:
		old, _, err := DecodeAuthorIDRepoint(c)
		if err != nil {
			return nil, false
		}
		id := old.AuthorID
		return &id, true
	}
	return nil, false
}

// deletedAuthor is the author an author_merge_delete / author_reclassify_delete
// row deleted.
func deletedAuthor(c *database.OperationChange) (int, bool) {
	if c.ChangeType != ChangeTypeAuthorMergeDelete && c.ChangeType != ChangeTypeAuthorReclassifyDelete {
		return 0, false
	}
	snap, err := decodeSnapshot(c)
	if err != nil {
		return 0, false
	}
	return snap.ID, true
}

// SeriesView is store as the revert will see its series once every
// series_row_delete row recorded restored so far has been reverted: a series
// such a row brings back reads as live. A nil plan, or one with none, returns
// store unchanged.
func (p *RevertPlan) SeriesView(store SeriesLookup) SeriesLookup {
	if p == nil || len(p.restoredSeries) == 0 {
		return store
	}
	return restoredSeriesView{SeriesLookup: store, restored: p.restoredSeries}
}
