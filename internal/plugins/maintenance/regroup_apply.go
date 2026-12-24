// file: internal/plugins/maintenance/regroup_apply.go
// guid: e2a7c9d4-1f68-4b03-9c5e-7a0d3f814b62

// Package maintenance — the APPLY path for the regroup review queue (PR-B2).
//
// B1 (regroup_shattered_ai.go) is a dry-run producer: it writes one review-queue
// HOLD per candidate folder and touches ZERO books. B2 is what makes the "Approve"
// button in the review UI actually merge. It supplies one apply function per
// executable ACTION; the review handler dispatches on the chosen action and, on a
// nil error, transitions the item to "applied" (handler.go:approveOne).
//
// Three actions have an apply function:
//   - combine       → collapse N single-file books into 1 (CombineBooks).
//   - version-group → share a VersionGroupID + designate one primary, via
//     UpdateBook (NOT MergeBooks — both editions must stay visible; locked #8).
//   - duplicate-of  → merge the folder's debris INTO a canonical book that lives
//     outside the folder (CombineBooks again). The canonical book is read from the
//     dedup track's candidate rows, which is the only place that relationship is
//     recorded; this file's classifier cannot see outside one folder.
//
// The remaining two actions resolve without an apply function, by design:
// `separate` is a decision that the on-disk state is already correct (handler.go
// records it and returns), and `insufficient-evidence` is emitted BY the machine
// and is not a choice a human can approve.
//
// 🔴 DISPATCH MOVED FROM Kind TO ACTION ON 2026-08-06 (owner item 2), and this
// comment used to claim a safety property the code no longer has. It read
// "regroup.anthology and regroup.ambiguous are deliberately handler-less", i.e. no
// ambiguous hold could ever merge anything. That is FALSE now: an `ambiguous` hold
// whose evidence recommends `combine` (24 of 356 measured on 2026-08-06) dispatches
// straight into ApplyMultidisc, which retires absorbed Book rows (soft-deleted and
// journaled since 2026-09-13; the approval is undone by reverting the
// undo_operation id ApplyMultidisc logs, POST /operations/:id/revert, since
// POST /merge/undo/:journal_id was retired, 01-P81h). The gate is
// no longer the Kind — it is the recommendation, which refuses `combine` unless a
// strict majority of members have a KNOWN runtime and those runtimes are short.
// (Anthology had already lost its handler-less status on 2026-07-26, when an
// anthology became one book to combine rather than several to split.)
//
// `separate` and `insufficient-evidence` have no apply function and never will:
// the first is a status transition (every member is already its own book), the
// second is not a decision a human may pick at all.
//
// DATA-LOSS SAFETY (this repo's dominant incident class is write-back wipes):
//   - Multidisc uses CombineBooks(ids, primary, nil) — a NIL override. The only
//     UpdateBook-on-survivor in merge.Service is gated behind a non-nil override, so
//     with nil the survivor row is never rewritten and its AcoustIDFingerprint /
//     Author / Series survive. Absorbed books' FILES move by file ID (fingerprints
//     ride along); absorbed ROWS are SOFT-deleted and journaled, with FilePath
//     cleared (the path now belongs to a survivor-owned file row). UndoCombine
//     reverses the whole apply, including the disc/track numbers stamped below.
//   - AFTER the combine, applyDiscTrackNumbers stamps the merged files' play order.
//     It re-reads the FULL BookFile rows (fingerprint retained) and writes ONLY
//     DiscNumber/TrackNumber via UpdateBookFile (which also restores the fingerprint
//     on an empty incoming value) — never a full/partial BookFile write-back. It is
//     guarded group-level ("any file already numbered → leave the whole set alone")
//     and best-effort (a numbering error warns, never fails the merge).
//   - Version-group sets ONLY VersionGroupID under each book's lock (ModifyBook),
//     then hands the primary flag to versionprimary. Never construct a
//     fresh/partial Book and write it back — UpdateBook is a full-column replace.
// Both paths are covered by regroup_apply_test.go's invariant assertions.
//
// GROUP-INTEGRITY GUARDS (holds can be DAYS older than their approve):
//   - Soft-deleted members (merged away since the dry-run) are skipped exactly
//     like vanished ones — GetBookByID does not filter MarkedForDeletion, so both
//     paths check it explicitly (a corpse must never be re-linked or made primary).
//   - The primary is decided over ALL current group members, including any
//     outside the hold, and every other live member is demoted — one primary
//     per group, always (see ApplyVersionGroup).
//   - Members spanning TWO OR MORE existing version groups are joined only as WHOLE
//     groups, and only when every live book in all of them is a copy of one book
//     (planGroupJoin). Anything else is REFUSED with a reason and writes nothing.

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"

	ulid "github.com/oklog/ulid/v2"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/itunesguard"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/regroup"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

var regroupLog = logger.New("regroup-apply")

// applyWrites tracks whether a review apply may have changed anything persistent. The
// apply functions below return an error wrapped by database.NothingWritten only when
// it has not: the review handler releases such a failure back to the queue and HOLDS
// every other one (see database.NothingWrittenError). So may starts false, is set true
// at the first step that can write, and is cleared again only where a refusal is shown
// to precede every write. A step that cannot say whether it wrote sets it: the safe
// direction.
type applyWrites struct{ may bool }

// classify marks err as nothing-written while no write may have landed. A nil error
// stays nil. It runs as a deferred call, so every return of an apply function is
// classified by where it left may, with no per-return bookkeeping to forget.
func (w *applyWrites) classify(err error) error {
	if err == nil || w.may {
		return err
	}
	return database.NothingWritten(err)
}

// combine runs CombineBooks with a nil override. CombineBooks is opaque: it writes an
// undo journal and then moves files and soft-deletes books, and an error after that
// leaves a partial merge, so any failure is taken as having written (w.may). The one
// exceptions are merge.ErrITunesProtected (GuardITunesProtected is CombineBooks' only
// iTunes refusal and runs before the journal or any other write, so it changes
// nothing) and a refusal for want of the complete file-holder list while memdb warms
// up (refusedForWarmup). The other typed refusals (BookNotFoundError, SoftDeletedInputError) are
// NOT exempted: the same BookNotFoundError is also returned by CombineBooks' soft-delete
// step, after files have moved. Its untyped store-read errors before the journal are
// held conservatively for the same reason: they cannot be told apart from a later one.
func (w *applyWrites) combine(c bookCombiner, ids []string, primaryID string) (*merge.CombineResult, error) {
	before := w.may
	w.may = true
	res, err := c.CombineBooks(ids, primaryID, nil) // nil override = survivor metadata untouched
	if errors.Is(err, merge.ErrITunesProtected) || refusedForWarmup(err) {
		w.may = before
	}
	return res, err
}

// refusedForWarmup reports whether err is CombineBooks refusing because the complete
// list of the rows holding a file is not available yet (memdb is warming up: "retry
// later"). Everything CombineBooks does before its undo journal is a read, and every
// error after the journal comes back as a *merge.CombineIncompleteError, so a lookup
// refusal that is not one changed nothing and the item may go back to the queue
// instead of being held as interrupted.
func refusedForWarmup(err error) bool {
	if !errors.Is(err, database.ErrOwnershipLookupIncomplete) {
		return false
	}
	_, afterJournal := errors.AsType[*merge.CombineIncompleteError](err)
	return !afterJournal
}

// reportCombineWarnings puts what a committed combine reported as left undone (a
// file it could not attach to the survivor: CombineResult.Warnings) where the
// reviewer sees it. The combine has already merged, so the item is applied and the
// apply returns nil; the lines go to the log and, through database.AddApplyNotice,
// to the note of the approve response (bulk approve: notes). Before this the regroup
// apply logged only the counts, so a held-path warning reached nobody.
func reportCombineWarnings(ctx context.Context, item database.ReviewItem, what string, res *merge.CombineResult) {
	for _, w := range res.Warnings {
		regroupLog.Warn("regroup apply: the combine committed but left a file unattached: item=%s %s survivor=%s undo_journal=%s warning=%s",
			logger.SanitizeLogValue(item.ID), logger.SanitizeLogValue(what), logger.SanitizeLogValue(res.PrimaryID),
			logger.SanitizeLogValue(res.JournalID), logger.SanitizeLogValue(w))
		database.AddApplyNotice(ctx, fmt.Sprintf("%s: %s (undo journal %s)", what, w, res.JournalID))
	}
}

// bookCombiner is the slim slice of merge.Service the multidisc apply path needs.
// Narrowing to an interface keeps the apply function unit-testable without a full
// merge service while the real wiring passes *merge.Service.
type bookCombiner interface {
	CombineBooks(bookIDs []string, primaryID string, override *merge.CombineOverride) (*merge.CombineResult, error)
}

// candidateLister reads the dedup track's candidate rows for one entity. It is the
// existing record of "these two books are the same thing", which is exactly the
// evidence ActionDuplicateOf needs and the regroup classifier never gathers.
type candidateLister interface {
	ListCandidatesForEntity(entityType, entityID, status string) ([]database.DedupCandidate, error)
}

// nominatingCandidateStatuses is the AFFIRMATIVE set: a dedup candidate may
// nominate a canonical target for ActionDuplicateOf only while it is in one of
// these statuses. It is an allow-list on purpose. The dedup track grows new
// terminal statuses over time ("merged", "stale-fp", "stale-drain", ...) and
// every one of them means "this pair is no longer live evidence"; an allow-list
// makes a new status inert until someone decides it should nominate, where a
// deny-list would let it nominate by default.
var nominatingCandidateStatuses = map[string]bool{
	"pending": true,
}

// candidateMayNominate is the single gate between a dedup candidate row and a
// merge target. Two checks, in this order:
//
//  1. Veto: a TERMINAL status (database.IsTerminalCandidateStatus — "dismissed",
//     a human said "these are not the same book"; "merged", the pair was already
//     acted on and its other half is debris) never nominates. The veto is
//     re-applied in Go on every row that comes back, in addition to the status
//     the store query asked for, so a lister that ignores the status argument
//     (or a row whose status changed under us between the query and the read)
//     still cannot turn a human's "no" into a merge. The vocabulary lives in
//     ONE place, the store; this file used to carry its own copy and that copy
//     named two statuses ("rejected", "separate") that nothing ever writes.
//  2. Allow-list: only nominatingCandidateStatuses may nominate. "stale-fp" and
//     "stale-drain" fall here — they are not verdicts, just machine
//     reclassifications a rescan may revise, so they are not vetoed, but they
//     are not evidence of a live duplicate either.
//
// The veto runs first so that a status mistakenly present in both sets is still
// a veto.
func candidateMayNominate(c database.DedupCandidate) bool {
	if database.IsTerminalCandidateStatus(c.Status) {
		return false
	}
	return nominatingCandidateStatuses[c.Status]
}

// nominateDuplicateTargets returns the set of book IDs, outside memberSet, that
// the dedup track's LIVE candidates name as the other half of a pair with any
// member. Dismissed candidates never nominate — see candidateMayNominate.
func nominateDuplicateTargets(cands candidateLister, members []string, memberSet map[string]bool) (map[string]bool, error) {
	nominations := map[string]bool{}
	for _, id := range members {
		for status := range nominatingCandidateStatuses {
			rows, lerr := cands.ListCandidatesForEntity("book", id, status)
			if lerr != nil {
				return nil, fmt.Errorf("regroup duplicate-of apply: list %s candidates for %s: %w", status, id, lerr)
			}
			for _, c := range rows {
				if !candidateMayNominate(c) {
					continue
				}
				for _, side := range []string{c.EntityAID, c.EntityBID} {
					if side != "" && !memberSet[side] {
						nominations[side] = true
					}
				}
			}
		}
	}
	return nominations, nil
}

// ApplyMultidisc builds the apply function for regroup.multidisc holds: it collapses
// the folder's single-file books into ONE multi-file book via CombineBooks.
//
// The returned func matches reviewhandler.ApplyFunc structurally (an unnamed func
// type is assignable to the named type), so the wiring registers it directly without
// this package importing the server handler.
func ApplyMultidisc(store multidiscApplier, combiner bookCombiner) func(context.Context, database.ReviewItem) error {
	return func(ctx context.Context, item database.ReviewItem) (err error) {
		var w applyWrites
		defer func() { err = w.classify(err) }()
		if err := ctx.Err(); err != nil {
			return err
		}
		p, err := decodeRegroupPayload(item)
		if err != nil {
			return err
		}
		if err := p.joinRefusal(); err != nil {
			return err
		}
		// Retry tolerance: only combine members that still resolve. A double-approve,
		// or a re-approve after a partial failure, must not error on already-absorbed
		// (soft-deleted) rows.
		present, err := presentMembers(store, p.MemberBookIDs)
		if err != nil {
			return err
		}
		if len(present) < 2 {
			slog.Info("regroup multidisc apply: <2 members remain — already applied, no-op",
				"item", item.ID, "folder", p.Folder, "present", len(present))
			return nil
		}
		if _, err := recheckRuntimes(store, p, present); err != nil {
			return fmt.Errorf("regroup multidisc apply: %w", err)
		}
		primaryID := pickPrimary(present)
		res, err := w.combine(combiner, present, primaryID)
		if err != nil {
			return fmt.Errorf("regroup multidisc apply: combine %q (%d books): %w", p.Folder, len(present), err)
		}
		slog.Info("regroup multidisc apply: collapsed folder",
			"item", item.ID, "folder", p.Folder, "survivor", res.PrimaryID, "undo_journal", res.JournalID,
			"undo_operation", res.OperationID, "files_moved", res.FilesMoved, "books_soft_deleted", res.BooksDeleted)
		reportCombineWarnings(ctx, item, fmt.Sprintf("combine of %q", p.Folder), res)

		// Stamp the merged book's files with the per-file disc/track order the classifier
		// derived. Best-effort: the combine (the actual merge) already committed, so a
		// numbering failure logs a warning but does NOT fail the review item — leaving
		// it "failed" would wrongly imply the books weren't merged.
		//
		// Nothing finishes a numbering left incomplete here: a re-approve finds <2
		// members and no-ops, and the group guard in applyDiscTrackNumbers leaves a
		// survivor alone once any row carries a number. So once CombineBooks has
		// committed, the numbering runs to the end under context.WithoutCancel: ctx is
		// the review handler's request context, and a client disconnect or proxy
		// timeout must not stop it halfway. ctx is honoured only before the combine.
		if n, derr := applyDiscTrackNumbers(context.WithoutCancel(ctx), store, res.PrimaryID, p); derr != nil {
			slog.Warn("regroup multidisc apply: disc/track numbering incomplete",
				"item", item.ID, "folder", p.Folder, "survivor", res.PrimaryID, "updated", n, "err", derr)
		} else if n > 0 {
			slog.Info("regroup multidisc apply: set disc/track numbers",
				"item", item.ID, "survivor", res.PrimaryID, "files_numbered", n)
		}
		return nil
	}
}

// applyDiscTrackNumbers writes the payload's per-file (disc, track) order onto the
// merged survivor's BookFile rows. It returns the number of files updated.
//
// Safety rules (this repo's dominant incident class is BookFile write-back wipes):
//   - Reads the FULL rows via GetBookFiles (fingerprint retained in storage) and
//     mutates ONLY DiscNumber/TrackNumber, then writes via UpdateBookFiles — per row
//     the same write as UpdateBookFile, which restores AcoustIDFingerprint on an
//     empty incoming value. Never a full fresh/partial BookFile write-back.
//   - ONE UpdateBookFiles call for the whole survivor, so its aggregates are
//     recomputed once, not once per row (per-row UpdateBookFile re-read every row
//     of the survivor after each write: O(n^2) on a many-file book). A failed row
//     does not stop the rows after it; the returned count is the rows applied and
//     the error names every failed row. ctx is passed through, but ApplyMultidisc
//     hands it a WithoutCancel context: a partial numbering cannot be finished
//     later (see the call site).
//   - GROUP-LEVEL "already set → leave it" guard: if ANY survivor file already carries
//     disc/track metadata, the whole group is left untouched. That both honors the
//     owner's "unless the disk is already set, then leave it" and prevents a collision
//     between a pre-tagged file's track and a freshly-sequenced one.
//   - Backward compatible: a hold written before DiscNumbers/TrackNumbers existed has
//     empty arrays → no-op.
func applyDiscTrackNumbers(ctx context.Context, store bookFileTrackWriter, survivorID string, p regroupPayload) (int, error) {
	if len(p.DiscNumbers) == 0 || len(p.TrackNumbers) == 0 {
		return 0, nil // old payload or a non-confident kind — nothing to assign
	}
	// Map each member FilePath → its (disc, track). Files/DiscNumbers/TrackNumbers are
	// parallel by index; guard against a short/ragged array rather than trusting length.
	type dt struct{ disc, track int }
	want := make(map[string]dt, len(p.Files))
	for i, path := range p.Files {
		if i < len(p.DiscNumbers) && i < len(p.TrackNumbers) {
			want[path] = dt{p.DiscNumbers[i], p.TrackNumbers[i]}
		}
	}
	files, err := store.GetBookFiles(survivorID)
	if err != nil {
		return 0, fmt.Errorf("read survivor files: %w", err)
	}
	// Group-level guard: respect any pre-existing disc/track tagging on the whole set.
	for i := range files {
		if files[i].DiscNumber != 0 || files[i].TrackNumber != 0 {
			slog.Info("regroup multidisc apply: survivor already carries disc/track metadata — leaving as-is",
				"survivor", survivorID)
			return 0, nil
		}
	}
	var toWrite []*database.BookFile
	for i := range files {
		f := &files[i] // full row incl. AcoustIDFingerprint
		d, ok := want[f.FilePath]
		if !ok || (d.disc == 0 && d.track == 0) {
			continue
		}
		f.DiscNumber = d.disc
		f.TrackNumber = d.track
		toWrite = append(toWrite, f)
	}
	if len(toWrite) == 0 {
		return 0, nil
	}
	updated, err := store.UpdateBookFiles(ctx, toWrite, nil)
	if err != nil {
		return updated, fmt.Errorf("set disc/track numbers: %w", err)
	}
	return updated, nil
}

// ApplyVersionGroup builds the apply function for regroup.version-group holds: it
// links the folder's members (e.g. an Abridged + an Unabridged edition) into one
// version group by giving them a shared VersionGroupID and designating one primary.
//
// LOCKED decision #8 (plan §B3): this uses UpdateBook, NOT merge.MergeBooks —
// MergeBooks soft-deletes the loser, but a version group must keep BOTH editions
// visible (the user picks which to play). The group-ID-reuse mirrors
// merge/service.go: reuse an existing VersionGroupID if any member already has one.
//
// WRITES, for the review handler's hold-or-release decision (applyWrites): everything
// before the link loop below only reads or checks, so a failure there wrote nothing.
// The loop writes member by member, so a failure at a later member leaves the earlier
// ones linked; it counts as written once any member's write was attempted. The
// hand-off after it is opaque, except a versionprimary.ErrWriteRefused, which that
// hand-off documents as having written nothing (the link may still stand).
func ApplyVersionGroup(store versionGroupWriter) func(context.Context, database.ReviewItem) error {
	return func(ctx context.Context, item database.ReviewItem) (err error) {
		var w applyWrites
		defer func() { err = w.classify(err) }()
		if err := ctx.Err(); err != nil {
			return err
		}
		p, err := decodeRegroupPayload(item)
		if err != nil {
			return err
		}
		if err := p.joinRefusal(); err != nil {
			return err
		}
		// Resolve all members up front (atomic-validate-then-write). Prefer an
		// existing VersionGroupID for idempotency — a re-approve then re-links to the
		// same group instead of minting a fresh one every time. A soft-deleted member
		// (merged away between the B1 dry-run and this approve) is treated exactly
		// like a vanished one: GetBookByID does NOT filter MarkedForDeletion rows, so
		// without the explicit check a corpse could be re-linked into the group —
		// or, having the smallest ULID, even be designated primary.
		books := make([]*database.Book, 0, len(p.MemberBookIDs))
		groups := map[string][]string{} // existing non-empty VersionGroupID → member IDs holding it
		for _, id := range p.MemberBookIDs {
			b, err := store.GetBookByID(id)
			if err != nil {
				return fmt.Errorf("regroup version-group apply: lookup %s: %w", id, err)
			}
			if b == nil {
				slog.Info("regroup version-group apply: skipping member",
					"item", item.ID, "book", id, "reason", "not found (hard-deleted since hold was created)")
				continue
			}
			if b.IsSoftDeleted() {
				slog.Info("regroup version-group apply: skipping member",
					"item", item.ID, "book", id, "reason", "soft-deleted (merged away since hold was created)")
				continue
			}
			books = append(books, b)
			if b.VersionGroupID != nil && *b.VersionGroupID != "" {
				groups[*b.VersionGroupID] = append(groups[*b.VersionGroupID], id)
			}
		}
		if len(books) < 2 {
			slog.Info("regroup version-group apply: <2 members remain — nothing to group",
				"item", item.ID, "folder", p.Folder, "present", len(books))
			return nil
		}
		target := ""
		joinWinner := "" // the copy a join of several groups keeps listed
		if len(groups) > 1 {
			// books grows by the other live versions of every group: a group is
			// joined whole, so none is left behind without a primary.
			books, target, joinWinner, err = planGroupJoin(ctx, store, item.ID, books, groups)
			if err != nil {
				return err
			}
		}
		if len(groups) == 1 {
			for gid := range groups {
				target = gid
			}
		}
		if target == "" {
			target = ulid.Make().String()
		}
		// A reused group that already has a live explicit primary keeps the
		// right to it: a member JOINING that group arrives as explicit false,
		// so it is not a second incumbent that would make the hand-off below
		// re-rank a healthy group (the scanner's joinPrimaryFlag, same rule).
		// In a fresh group every member keeps its flag and the rule decides.
		// Membership lock: every member's group as this item read it above
		// (the no-group sentinel for an ungrouped one) and target, in one
		// acquisition (versionprimary.LockPlannedGroups), held across the
		// reused group's read and the link writes, and released before the
		// hand-off below (which takes it itself). The target and the
		// cross-group refusal were planned from that read, so a member whose
		// group changed since -- or that vanished -- fails the item with
		// ErrMembershipChanged before anything is written.
		planned := make(map[string]string, len(books))
		for _, b := range books {
			planned[b.ID] = ""
			if b.VersionGroupID != nil {
				planned[b.ID] = *b.VersionGroupID
			}
		}
		unlockGroups, lockedGroups, err := versionprimary.LockPlannedGroups(store, nil, planned, target)
		if err != nil {
			return fmt.Errorf("regroup version-group apply: lock version groups: %w", err)
		}
		groupsLocked := true
		releaseGroups := func() {
			if groupsLocked {
				groupsLocked = false
				unlockGroups()
			}
		}
		defer releaseGroups()
		if len(groups) > 1 {
			if err := checkJoinedMembership(store, groups, planned); err != nil {
				return fmt.Errorf("regroup version-group apply: item %s: %w", item.ID, err)
			}
		}
		reusedHasPrimary := false
		var current []database.Book
		if len(groups) > 0 {
			current, err = store.GetBooksByVersionGroup(target)
			if err != nil {
				return fmt.Errorf("regroup version-group apply: list group %s members: %w", target, err)
			}
			for i := range current {
				m := &current[i]
				if !m.IsSoftDeleted() && m.IsPrimaryVersion != nil && *m.IsPrimaryVersion {
					reusedHasPrimary = true
				}
			}
		}
		// No iTunes book's primary flag is ever written (itunesguard). Two
		// writes follow: the link (a joiner of a reused group with a primary
		// arrives explicit false) and the hand-off over the linked group. Both
		// are checked HERE, before any write, over the membership the group
		// will have (versionprimary.GuardPlanned, and GuardPlannedCrown for a
		// held group's fallback crown), so a refusal fails the item with
		// nothing linked and no flag written.
		rootDir := libroot.Dir()
		mayWrite := itunesguard.MayWriteIgnoringPathRef(store, target)
		afterLink := make([]database.Book, 0, len(current)+len(books))
		inHold := make(map[string]bool, len(books))
		for _, b := range books {
			inHold[b.ID] = true
		}
		for i := range current {
			if !inHold[current[i].ID] {
				afterLink = append(afterLink, current[i])
			}
		}
		for _, b := range books {
			m := *b
			joiner := m.VersionGroupID == nil || *m.VersionGroupID != target
			if joiner && reusedHasPrimary && b.ID != joinWinner {
				// A joiner that is already explicit false keeps its flag, so
				// there is no flag write to ask about.
				if b.IsPrimaryVersion == nil || *b.IsPrimaryVersion {
					if err := mayWrite(b); err != nil {
						return fmt.Errorf("regroup version-group apply: join %s to version group %s: %w", b.ID, target, err)
					}
				}
				f := false
				m.IsPrimaryVersion = &f
			}
			vg := target
			m.VersionGroupID = &vg
			afterLink = append(afterLink, m)
		}
		if err := checkLinkedGroup(store, target, books, afterLink); err != nil {
			return err
		}
		held := false
		if joinWinner != "" {
			err = versionprimary.GuardPlannedCrown(store, target, afterLink, joinWinner, versionprimary.Env{MayWrite: mayWrite})
		} else {
			held, err = versionprimary.GuardPlanned(ctx, store, target, afterLink, versionprimary.Env{RootDir: rootDir, MayWrite: mayWrite})
		}
		if err != nil {
			return fmt.Errorf("regroup version-group apply: primary hand-off of version group %s: %w", target, err)
		}
		if held {
			keep, kerr := heldGroupFallback(ctx, store, books, rootDir)
			if kerr != nil {
				return fmt.Errorf("regroup version-group apply: choose the primary of held group %s: %w", target, kerr)
			}
			if err := versionprimary.GuardPlannedCrown(store, target, afterLink, keep, versionprimary.Env{MayWrite: mayWrite}); err != nil {
				return fmt.Errorf("regroup version-group apply: crown the primary of held group %s: %w", target, err)
			}
		}
		// Link: set VersionGroupID (and a joiner's flag, above), under the
		// book's write lock (ModifyBook), so a column another writer commits
		// between the hold read and this write is not reverted (audit
		// A1#15). Skip the write when the row is already in the group
		// (idempotent). The primary is decided below over the whole group.
		for _, b := range books {
			vg := target
			attempted := false
			written, err := store.ModifyBook(b.ID, func(cur *database.Book) error {
				if cur.VersionGroupID != nil && *cur.VersionGroupID == target {
					return database.ErrSkipBookWrite
				}
				if g, ok := lockedGroups[cur.ID]; ok {
					if err := versionprimary.CheckMembership(cur, g); err != nil {
						return err
					}
				}
				cur.VersionGroupID = &vg
				if reusedHasPrimary && b.ID != joinWinner {
					f := false
					cur.IsPrimaryVersion = &f
				}
				attempted = true // returning nil makes ModifyBook write the row
				return nil
			})
			// A write that was attempted counts whether or not it succeeded: a failed
			// update is not known to have changed nothing.
			if attempted {
				w.may = true
			}
			if err != nil {
				return fmt.Errorf("regroup version-group apply: set version group on %s: %w", b.ID, err)
			}
			if written == nil {
				return fmt.Errorf("regroup version-group apply: set version group on %s: book not found", b.ID)
			}
		}
		releaseGroups()
		// Primary: the shared rule over EVERY current member of the group,
		// including members of a reused group that are not in this hold.
		// versionprimary.EnsureSinglePrimary keeps a healthy incumbent,
		// otherwise crowns the best eligible member (organized, files present
		// under the library root) and demotes every other live member, nil
		// flags included. Until 2026-09-24 the smallest ULID in the hold was
		// crowned whatever its state, and a group reused with a healthy
		// primary outside the hold had that primary demoted.
		//
		// When the rule holds the group, the approve still has to designate
		// one: the reviewer linked these books as versions, and leaving the
		// group with no primary (or with each former standalone book still
		// primary) hides editions or lists them twice. This is the one
		// hand-off site that writes to a held group. It crowns the first
		// hold member (by ULID) that is itself eligible -- Elect also holds
		// when an eligible copy exists but a better one sits outside the
		// library -- and only when none is, the smallest ULID (pickPrimary),
		// as before. version-group-primary-repair re-ranks the group later.
		//
		// Both hand-offs ask the iTunes guard (Env.MayWrite) again, under the
		// group lock, about exactly the members they would write: the
		// pre-link check above ran without that lock. A refusal here (the
		// group changed in between) writes no flag, but the link stands and
		// the item fails with the refusal (versionprimary.ErrWriteRefused)
		// for a human.
		//
		// Joining several groups is the exception to keeping the incumbent: each
		// group had its own, and planGroupJoin compared them all. Its choice is
		// crowned, or the surviving group's incumbent would stay listed over it.
		var res versionprimary.HandoffResult
		if joinWinner != "" {
			res, err = versionprimary.CrownEnv(store, target, joinWinner, versionprimary.Env{MayWrite: mayWrite})
		}
		if err == nil && res.PrimaryID == "" { // no join, or its choice was trashed since
			res, err = versionprimary.EnsureSinglePrimary(ctx, store, target, versionprimary.Env{RootDir: rootDir, MayWrite: mayWrite})
		}
		if err != nil {
			w.may = w.may || !errors.Is(err, versionprimary.ErrWriteRefused)
			return fmt.Errorf("regroup version-group apply: decide the primary of %s: %w", target, err)
		}
		if res.Outcome == versionprimary.OutcomeHeld {
			keep, kerr := heldGroupFallback(ctx, store, books, rootDir)
			if kerr != nil {
				return fmt.Errorf("regroup version-group apply: choose the primary of held group %s: %w", target, kerr)
			}
			if res, err = versionprimary.CrownEnv(store, target, keep, versionprimary.Env{MayWrite: mayWrite}); err != nil {
				w.may = w.may || !errors.Is(err, versionprimary.ErrWriteRefused)
				return fmt.Errorf("regroup version-group apply: crown the primary of held group %s: %w", target, err)
			}
		}
		regroupLog.Info("regroup version-group apply: item %s linked %d members of %s into version group %s, primary %s (%s)",
			logger.SanitizeLogValue(item.ID), len(books), logger.SanitizeLogValue(p.Folder),
			logger.SanitizeLogValue(target), logger.SanitizeLogValue(res.PrimaryID), res.Outcome)
		return nil
	}
}

// planGroupJoin decides whether the version groups a hold's members sit in may become
// one, which of them survives, and which copy stays listed. It writes nothing.
//
// Groups are joined whole: every live version in them, on the card or not, must be a
// copy of one book (regroup.SameBook, over the books as they are now). A group that also holds something else was linked wrongly before, and joining
// it would spread the mistake. The surviving group is the one holding the copy the shared
// rule elects over all of them, so the copy that stays listed is organized with its files
// on disk; when the rule elects nobody the join is refused, because every group's listed
// copy but one is about to be hidden.
//
// Trashed versions stay in their old group: restored later, one is listed again rather
// than hidden, which is the visible side to err on.
func planGroupJoin(ctx context.Context, store versionGroupWriter, itemID string, books []*database.Book, groups map[string][]string) ([]*database.Book, string, string, error) {
	gids := slices.Sorted(maps.Keys(groups))
	refuse := func(why string) error {
		return fmt.Errorf("regroup version-group apply: item %s members span %d existing version groups %v — refusing to join them: %s; resolve manually",
			itemID, len(gids), gids, why)
	}
	all := slices.Clone(books)
	seen := make(map[string]bool, len(books))
	for _, b := range books {
		seen[b.ID] = true
	}
	for _, gid := range gids {
		members, err := store.GetBooksByVersionGroup(gid)
		if err != nil {
			return nil, "", "", fmt.Errorf("regroup version-group apply: list group %s members: %w", gid, err)
		}
		for i := range members {
			if m := &members[i]; !m.IsSoftDeleted() && !seen[m.ID] {
				seen[m.ID] = true
				all = append(all, m)
			}
		}
	}
	same, err := areCopies(store, books, all[len(books):])
	if err != nil {
		return nil, "", "", err
	}
	if !same {
		return nil, "", "", refuse(fmt.Sprintf("their %d books are not all copies of one book", len(all)))
	}
	rows := make([]database.Book, 0, len(all))
	for _, b := range all {
		rows = append(rows, *b)
	}
	winner, err := versionprimary.ChooseSinglePrimary(ctx, store, rows, versionprimary.Env{RootDir: libroot.Dir()})
	if err != nil {
		return nil, "", "", fmt.Errorf("regroup version-group apply: choose the primary of groups %v: %w", gids, err)
	}
	if winner == "" {
		return nil, "", "", refuse("no copy is clearly the best one with all of its files in the library")
	}
	for _, b := range all {
		if b.ID == winner && b.VersionGroupID != nil && *b.VersionGroupID != "" {
			return all, *b.VersionGroupID, winner, nil
		}
	}
	return all, gids[0], winner, nil // the winner has no group yet
}

// areCopies reports whether card's books, and the books linked to them, are all copies
// of one book as they are now (regroup.SameBook).
func areCopies(store versionGroupWriter, card, linked []*database.Book) (bool, error) {
	view := func(books []*database.Book) ([]regroup.ShatterBook, error) {
		views := make([]regroup.ShatterBook, 0, len(books))
		for _, b := range books {
			files, err := store.GetBookFiles(b.ID)
			if err != nil {
				return nil, fmt.Errorf("regroup version-group apply: files of %s: %w", b.ID, err)
			}
			views = append(views, shatterBookOf(b, files))
		}
		return views, nil
	}
	c, err := view(card)
	if err != nil {
		return false, err
	}
	l, err := view(linked)
	if err != nil {
		return false, err
	}
	return regroup.SameBook(c, l), nil
}

// checkLinkedGroup refuses a link that would leave the group wrong. members is the
// group's whole membership after the link, books the card's.
//
//   - When the card's books are copies of one book, the group they join must hold only
//     copies of it too: a main version already there would otherwise hide a different
//     book, or be hidden by one. A card that links different editions is not checked.
//   - A listed book that still carries a merge mark is never demoted by the primary rule,
//     so the group would keep two listed copies.
func checkLinkedGroup(store versionGroupWriter, target string, books []*database.Book, members []database.Book) error {
	alive := versionprimary.StoreAlive(store)
	onCard := make(map[string]bool, len(books))
	for _, b := range books {
		onCard[b.ID] = true
	}
	var linked []*database.Book
	for i := range members {
		m := &members[i]
		if m.IsSoftDeleted() {
			continue
		}
		if !onCard[m.ID] {
			linked = append(linked, m)
		}
		if (m.IsPrimaryVersion == nil || *m.IsPrimaryVersion) && !versionprimary.Electable(m, alive) {
			return fmt.Errorf("regroup version-group apply: book %s is listed but marked as merged into another book, so version group %s would list two copies; clear the mark first", m.ID, target)
		}
	}
	if len(linked) == 0 {
		return nil
	}
	copies, err := areCopies(store, books, nil)
	if err != nil || !copies {
		return err
	}
	same, err := areCopies(store, books, linked)
	if err != nil {
		return err
	}
	if !same {
		return fmt.Errorf("regroup version-group apply: version group %s also holds a book that is not a copy of the ones on this card — refusing to link; resolve manually", target)
	}
	return nil
}

// checkJoinedMembership re-lists the groups about to be joined under their locks: a live
// version that is not in planned arrived after planGroupJoin judged them, so nobody
// checked that it is the same book.
func checkJoinedMembership(store versionGroupWriter, groups map[string][]string, planned map[string]string) error {
	for gid := range groups {
		members, err := store.GetBooksByVersionGroup(gid)
		if err != nil {
			return fmt.Errorf("list group %s members: %w", gid, err)
		}
		for i := range members {
			if _, ok := planned[members[i].ID]; !ok && !members[i].IsSoftDeleted() {
				return fmt.Errorf("book %s joined version group %s since it was read: %w", members[i].ID, gid, versionprimary.ErrMembershipChanged)
			}
		}
	}
	return nil
}

// heldGroupFallback picks the member a version-group apply crowns when
// versionprimary holds the group: the smallest-ULID hold member that is itself
// eligible (organized, files present under rootDir), else the smallest ULID.
func heldGroupFallback(ctx context.Context, store versionGroupWriter, books []*database.Book, rootDir string) (string, error) {
	ids := make([]string, len(books))
	byID := make(map[string]*database.Book, len(books))
	for i, b := range books {
		ids[i] = b.ID
		byID[b.ID] = b
	}
	sort.Strings(ids)
	loader := versionprimary.Loader{Files: store, Chapters: store, RootDir: rootDir}
	for _, id := range ids {
		cur, err := store.GetBookByID(id)
		if err != nil {
			return "", err
		}
		if cur == nil || cur.IsSoftDeleted() {
			continue
		}
		sig, err := loader.Load(ctx, cur, true)
		if err != nil {
			return "", err
		}
		if versionprimary.IneligibleReason(cur, sig) == "" {
			return id, nil
		}
	}
	return pickPrimary(ids), nil
}

// decodeRegroupPayload unmarshals the hold's JSON payload (the shape the producer
// wrote in buildRegroupPayload).
func decodeRegroupPayload(item database.ReviewItem) (regroupPayload, error) {
	var p regroupPayload
	if err := json.Unmarshal([]byte(item.Payload), &p); err != nil {
		return regroupPayload{}, fmt.Errorf("regroup apply: decode payload for item %s: %w", item.ID, err)
	}
	return p, nil
}

// presentMembers returns the subset of ids whose Book rows still resolve AND are
// not soft-deleted, preserving order. A read error is fatal (aborts before any
// mutation); a not-found is skipped. A MarkedForDeletion row is skipped too:
// GetBookByID does NOT filter soft-deleted books, and a hold can be days older
// than its approve — a member merged away in between must be treated exactly
// like a vanished one, or CombineBooks would move a corpse's files onto a
// survivor (and the corpse, holding the smallest ULID, could even be picked as
// the survivor itself).
func presentMembers(store bookByIDReader, ids []string) ([]string, error) {
	present := make([]string, 0, len(ids))
	for _, id := range ids {
		b, err := store.GetBookByID(id)
		if err != nil {
			return nil, fmt.Errorf("regroup apply: lookup %s: %w", id, err)
		}
		if b == nil {
			slog.Info("regroup apply: skipping member",
				"book", id, "reason", "not found (hard-deleted since hold was created)")
			continue
		}
		if b.IsSoftDeleted() {
			slog.Info("regroup apply: skipping member",
				"book", id, "reason", "soft-deleted (merged away since hold was created)")
			continue
		}
		present = append(present, id)
	}
	return present, nil
}

// pickPrimary chooses deterministically: the lexicographically smallest member ID.
// Member IDs are ULIDs (time-sortable), so the smallest is the earliest-created
// book, identical across retries (which the idempotency/partial-failure story
// relies on). It names the CombineBooks survivor for multidisc — the row that
// absorbs the others' files, not a version-group primary; merge.CombineBooks
// hands any group an absorbed book leaves on with versionprimary — and the
// fallback primary of a version-group apply only when versionprimary holds the
// group.
func pickPrimary(ids []string) string {
	primary := ids[0]
	for _, id := range ids[1:] {
		if id < primary {
			primary = id
		}
	}
	return primary
}

// ApplyDuplicateOf builds the apply function for a hold a reviewer decided is
// ActionDuplicateOf: the folder's members are debris of a book that already exists
// correctly somewhere else, so the debris is merged INTO that canonical book.
//
// This executes through the same machinery every other merge in the app uses —
// CombineBooks, the call ApplyMultidisc and the duplicates UI both make. The only
// thing that made duplicate-of special was never the merge, it was naming the
// canonical book: the regroup classifier reasons over ONE folder's names and
// runtimes, so it cannot see a book outside that folder. The dedup track already
// records exactly that relationship, so the target is READ from its candidate rows
// rather than re-derived here.
//
// Target resolution, and why it refuses rather than guesses:
//
//   - Collect every candidate touching any present member, and keep the partner IDs
//     that are NOT themselves members. Those are the canonical-book nominations.
//   - Exactly one distinct nomination → that is the survivor; merge the members into
//     it with CombineBooks(members+target, target).
//   - Zero → the dedup track has no opinion, so there is nothing to merge into.
//     Fail loudly: silently doing nothing would mark the hold decided (and "decided"
//     is sticky — UpsertReviewItem never re-offers a non-pending hold) while the
//     debris stayed on disk.
//   - More than one → ambiguous. Picking one would merge a book into an arbitrary
//     survivor and retire the others' rows. Error out so the item lands in
//     "failed" with both IDs named, exactly as ApplyVersionGroup refuses a
//     cross-group merge.
//
// Soft-deleted and vanished members are dropped by presentMembers before any of this,
// so a corpse can never be merged onto a survivor or become one.
func ApplyDuplicateOf(store multidiscApplier, combiner bookCombiner, cands candidateLister) func(context.Context, database.ReviewItem) error {
	return func(ctx context.Context, item database.ReviewItem) (err error) {
		var w applyWrites
		defer func() { err = w.classify(err) }()
		if err := ctx.Err(); err != nil {
			return err
		}
		p, err := decodeRegroupPayload(item)
		if err != nil {
			return err
		}
		if err := p.joinRefusal(); err != nil {
			return err
		}
		present, err := presentMembers(store, p.MemberBookIDs)
		if err != nil {
			return err
		}
		if len(present) == 0 {
			slog.Info("regroup duplicate-of apply: no members remain — nothing to merge",
				"item", item.ID, "folder", p.Folder)
			return nil
		}

		memberSet := make(map[string]bool, len(present))
		for _, id := range present {
			memberSet[id] = true
		}

		// Nominations are gathered across ALL members and de-duplicated, so N pieces of
		// debris pointing at the same canonical book is one nomination, not N. Only
		// LIVE candidates nominate: a pair a human dismissed is that human saying
		// "these are not the same book", and this apply must never merge over it.
		nominations, nerr := nominateDuplicateTargets(cands, present, memberSet)
		if nerr != nil {
			return nerr
		}

		targets := make([]string, 0, len(nominations))
		for id := range nominations {
			targets = append(targets, id)
		}
		sort.Strings(targets) // deterministic error text

		if len(targets) == 0 {
			return fmt.Errorf("regroup duplicate-of apply: folder %q has %d member(s) but the dedup track "+
				"names no book outside the folder for them to duplicate — nothing to merge into. Re-run the "+
				"dedup scan for these books, or choose combine/separate instead", p.Folder, len(present))
		}
		if len(targets) > 1 {
			return fmt.Errorf("regroup duplicate-of apply: folder %q is ambiguous — the dedup track names %d "+
				"different books outside the folder (%v); merging would retire rows on a guess. Resolve "+
				"the duplicate candidates first, then re-approve", p.Folder, len(targets), targets)
		}

		target := targets[0]
		// Verify the survivor is real and alive before merging anything into it: it was
		// named by a candidate row, which can outlive the book it points at (the exact
		// orphan class DeleteBook's cascade now prevents, but old rows predate it).
		tb, err := store.GetBookByID(target)
		if err != nil {
			return fmt.Errorf("regroup duplicate-of apply: lookup target %s: %w", target, err)
		}
		if tb == nil || tb.IsSoftDeleted() {
			return fmt.Errorf("regroup duplicate-of apply: folder %q names canonical book %s, but that book is "+
				"gone or merged away — the candidate row is stale. Re-run the dedup scan, then re-approve",
				p.Folder, target)
		}

		long, err := recheckRuntimes(store, p, present)
		if err != nil {
			return fmt.Errorf("regroup duplicate-of apply: %w", err)
		}
		if err := sameRecordingAs(store, long, tb); err != nil {
			return fmt.Errorf("regroup duplicate-of apply: %w", err)
		}

		res, err := w.combine(combiner, append(present, target), target)
		if err != nil {
			return fmt.Errorf("regroup duplicate-of apply: merge %q (%d books) into %s: %w",
				p.Folder, len(present), target, err)
		}
		slog.Info("regroup duplicate-of apply: merged debris into canonical book",
			"item", item.ID, "folder", p.Folder, "survivor", res.PrimaryID, "undo_journal", res.JournalID,
			"undo_operation", res.OperationID, "debris_merged", len(present), "files_moved", res.FilesMoved,
			"books_soft_deleted", res.BooksDeleted)
		reportCombineWarnings(ctx, item, fmt.Sprintf("merge of %q into %s", p.Folder, target), res)
		return nil
	}
}

// joinRefusal is the classifier's verdict that no action may join these members, however
// the reviewer reached it.
func (p regroupPayload) joinRefusal() error {
	if p.JoinRefused == "" {
		return nil
	}
	return fmt.Errorf("%q was not changed: %s", p.Folder, p.JoinRefused)
}
