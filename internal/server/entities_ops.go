// file: internal/server/entities_ops.go
// guid: 3f7e2a91-b4c6-4d85-9e13-7a2f10c84d32

// entities_ops registers the UOS-02 OperationDefs for author entity
// operations: author-merge and resolve-production-author. Production stopped
// registering them at the tasks flip (F5-18 step 4b); only this package's
// HEAD-mode test fixtures do (head_op_registrars_test.go).

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/authormerge"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/errhandling"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/entities"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/mediacore/tasks"
)

// authorMergeOpParams holds the parameters for the entities.author-merge op. It is
// the one definition of the wire shape: package handlers/entities builds it
// (entities.AuthorMergeOpParams) and Run decodes it here, so the two cannot drift.
type authorMergeOpParams = entities.AuthorMergeOpParams

// resolveProductionAuthorOpParams holds the parameters for the
// entities.resolve-production-author op.
type resolveProductionAuthorOpParams struct {
	AuthorID       int    `json:"author_id"`
	ProdAuthorName string `json:"prod_author_name"`
}

// authorMergeOpID is entities.author-merge.
const authorMergeOpID = "entities.author-merge"

// RegisterAuthorMergeOp registers the "entities.author-merge" v2 OperationDef.
func (s *Server) RegisterAuthorMergeOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.authorMergeDef())
}

// authorMergeDef is HEAD's definition of entities.author-merge.
func (s *Server) authorMergeDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              authorMergeOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "entities",
		DisplayName:     "Author Merge",
		Description:     "Merge one or more author records into a single canonical author, relinking all associated books.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		// Interactive: a person triggered this merge and is waiting on it, so it does
		// not wait out the post-restart startup warmup (see NoWarmupWait).
		NoWarmupWait: true,
		Timeout:      2 * time.Hour,
		// ResumeRequeue (was ResumeDrop, RESUME AUDIT 2026-09-11 (b); re-audited
		// 2026-12-07): a re-run from zero cannot double-merge. mergeAuthorsInto reads
		// the tombstone and skips, with no writes, an id already merged into keep; a
		// partly merged author lists only its remaining books, so no ledger row repeats.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: authorMergeOpID,
		Permissions:    []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p authorMergeOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("author-merge: decode params: %w", err)
				}
			}
			h := headEntities{s: s}
			return authorMergeCore(ctx, p, authorMergeEnv{
				t7Env:     t7HeadEnv(reporter, true),
				Writer:    h,
				StandDown: s.t7HeadAuthorStandDown(opsregistry.ReporterOpID(reporter)),
			})
		},
	}
}

// authorMergeWriter is the writes of entities.author-merge.
type authorMergeWriter interface {
	// MergeAuthors folds spec.MergeIDs into spec.KeepID (mergeAuthorsInto: relink,
	// journal for undo, merge-delete, tombstone).
	MergeAuthors(ctx context.Context, opID string, spec authorMergeSpec, canceled func() bool, step func(done, total int)) (authorMergeOutcome, bool)
	// AuthorMergeDone drops the caches the merge leaves stale: the duplicate-author
	// and author-list caches. Called after every merge, partial or not.
	AuthorMergeDone()
}

// authorMergeEnv is what the shared core takes from its shell (rules R2, R10).
type authorMergeEnv struct {
	t7Env
	Writer    authorMergeWriter
	StandDown t7StandDown
}

// authorMergeCore is the body of entities.author-merge, shared by HEAD's shell
// and the native kind.
func authorMergeCore(ctx context.Context, p authorMergeOpParams, env authorMergeEnv) error {
	// The op change ledger (opchange:<opID>:<changeID>) keys by this id.
	// It is an independent prefix keyspace with no parent row, and undo
	// reads it per-book, so moving both sides to the v2 id is safe.
	opID := env.OpID
	keepID := p.KeepID
	mergeIDs := p.MergeIDs

	// Stand the library scanner down for the whole merge, before the first
	// write: a concurrent library.scan rewrites book_authors on the rows
	// this loop repoints. Nothing is written when this refuses, so there is
	// nothing to invalidate.
	hold, herr := env.StandDown(ctx, "author-merge apply")
	if herr != nil {
		return fmt.Errorf("author-merge: %w", herr)
	}
	defer func() {
		errhandling.MustLog(hold.Finish(nil), "scan stand-down lapsed during the run; its lease was lost before release")
	}()

	env.Log(slog.LevelInfo, fmt.Sprintf("Merging %d author(s) into %q", len(mergeIDs), p.KeepName))
	env.progress(0, len(mergeIDs), "Starting author merge...")

	out, cancelled := env.Writer.MergeAuthors(ctx, opID, authorMergeSpec{
		KeepID:   keepID,
		MergeIDs: mergeIDs,
		// Locks are honoured unless the caller says otherwise: the Authors
		// view's request carries no such field, and a merge of many groups
		// from one click must not move a book whose author the owner pinned.
		HonorLocks: p.HonorLocks == nil || *p.HonorLocks,
		Scan:       scanLeaseFunc(hold.Renew),
	}, env.Canceled, func(done, total int) {
		env.progress(done, total, fmt.Sprintf("Merged %d/%d authors", done, total))
	})
	if cancelled {
		// The ids that DID merge before the cancel are gone.
		env.Writer.AuthorMergeDone()
		return fmt.Errorf("cancelled")
	}

	resultMsg := fmt.Sprintf("Author merge complete: merged %d, %d errors", out.Merged, len(out.Errors))
	env.Log(slog.LevelInfo, resultMsg)
	if len(out.Errors) > 0 {
		errDetail := strings.Join(out.Errors[:min(len(out.Errors), 10)], "; ")
		env.Log(slog.LevelWarn, fmt.Sprintf("Errors: %s", errDetail))
	}
	// Invalidate even on a partial failure: the ids that DID merge are gone.
	env.Writer.AuthorMergeDone()
	// A lost stand-down lease stops the loop part way, so it fails the op even
	// when the ids it never reached were all already merged: the run did not
	// finish under the gate.
	if failed := unmergedAuthorIDs(mergeIDs, keepID, out.MergedIDs); len(failed) > 0 || out.Aborted != "" {
		// Report failure rather than completing: the op used to return nil
		// here, so the UI treated a merge that left authors behind as done
		// and dropped the whole group. The id list is in a fixed form
		// (AuthorMergeFailedIDsPrefix) so the client can keep exactly the
		// variants that remain.
		detail := ""
		switch {
		case out.Aborted != "":
			detail = ": " + out.Aborted
		case len(out.Errors) > 0:
			detail = ": " + strings.Join(out.Errors[:min(len(out.Errors), 3)], "; ")
		}
		return fmt.Errorf("%s%s] of %d not merged, %d merged%s",
			AuthorMergeFailedIDsPrefix, joinInts(failed), len(mergeIDs), out.Merged, detail)
	}
	env.summary(authorMergeRunSummary(out.Merged, len(mergeIDs)))
	return nil
}

// headEntities is HEAD's write side for the author definitions: the server's
// store and caches.
type headEntities struct{ s *Server }

func (h headEntities) MergeAuthors(ctx context.Context, opID string, spec authorMergeSpec, canceled func() bool, step func(done, total int)) (authorMergeOutcome, bool) {
	return mergeAuthorsInto(ctx, h.s.Ops(), opID, spec, canceled, step)
}

func (h headEntities) AuthorMergeDone() {
	h.s.dedupCache.InvalidateAll()
	h.s.authorsCache.InvalidateAll()
}

// authorMergeNative is the native books.entities.author-merge kind. HEAD runs it
// only live (no preview), under the scan stand-down keyed by the run id.
func (s *Server) authorMergeNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(authorMergeOpID)
	c := t7Common(s.authorMergeDef(), sched)
	c.Effects = t7Writes(ops.ResBooks, ops.ResAuthors, ops.ResOperations).PerItem(t7Res(ops.ResBooks)...)
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			if err := t7LiveOnly(rc, kind); err != nil {
				return struct{}{}, err
			}
			p, err := t7DecodeNative[authorMergeOpParams](kind, raw)
			if err != nil {
				return struct{}{}, err
			}
			if err := t7NeedStore(kind, deps); err != nil {
				return struct{}{}, err
			}
			w, err := t7NewWriter(kind, deps, rc)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, authorMergeCore(rc.Context(), p, authorMergeEnv{
				t7Env:     t7NativeEnv(rc),
				Writer:    w,
				StandDown: t7NativeStandDown(rc, deps.StandDownKey),
			})
		},
	})
}

// authorMergeStore is what folding one author into another reads and writes.
type authorMergeStore interface {
	authorAssignStore
	database.AuthorRelinkLister
	// The field-lock reader (database.LoadFieldLocks).
	database.MetadataFieldStateReader
	authorMergeJournalStore
	GetAuthorByID(id int) (*database.Author, error)
	// GetAuthorByName: whether the merged author holds its own name entry, read
	// for the delete row journaled before the merge-delete.
	GetAuthorByName(name string) (*database.Author, error)
	// GetBookByID re-reads each book under its book lock before it is moved.
	GetBookByID(id string) (*database.Book, error)
	// The merge-delete itself (database.AuthorMergeDeleter) is a capability, not
	// part of this interface: mergeAuthorsInto resolves it from the store and
	// refuses the whole merge when the store does not offer it.
}

// authorMergeJournalStore: the undo ledger rows, and the aliases the merge moves
// (read to be journaled before the delete).
type authorMergeJournalStore interface {
	CreateOperationChange(change *database.OperationChange) error
	GetAuthorAliases(authorID int) ([]database.AuthorAlias, error)
}

// authorMergeSpec is one merge: fold MergeIDs into KeepID.
type authorMergeSpec struct {
	KeepID   int
	MergeIDs []int
	// HonorLocks leaves a book whose author_name is user-locked on the author it is
	// credited to. That author is then not deleted (a book still credits it) and the
	// lock is named in Errors. The zero value ignores locks; callers pass true
	// unless the user chose otherwise.
	HonorLocks bool
	// DryRun reads and decides everything a merge would, writes nothing, and
	// reports what it would have done in the outcome (Merged counts the authors
	// it would delete; Errors names the locks that would hold an author back).
	DryRun bool
	// Scan is the scan stand-down the CALLER already holds under the merge's op id;
	// the loop only renews its lease, once per author, and stops writing when the
	// lease is lost (the DedupSeries / MergeSeriesOptions.Scan contract). The
	// caller acquires, not the loop, because ai.author-scan-apply runs this loop
	// once per result and a hold keyed by the op id cannot be taken again after the
	// first loop releases it: one hold has to span all of them. Nil means no gate
	// is held (a preview, which writes nothing).
	Scan scanLeaseRenewer
}

// scanLeaseRenewer is the half of the scan stand-down a merge loop needs once its
// caller holds it. *Server and opsregistry.ScanStandDownGate satisfy it.
type scanLeaseRenewer interface {
	// RenewScanStandDown extends the holder's lease; false means the lease is gone
	// and the scanner has been (or is about to be) resumed.
	RenewScanStandDown(holderOpID string) bool
}

// authorMergeOutcome is what a merge did.
type authorMergeOutcome struct {
	// Aborted is set when the stand-down lease was lost and the loop stopped before
	// writing the next author. What was merged before stays merged.
	Aborted string
	// Merged counts authors this run folded in and deleted.
	Merged int
	// MergedIDs is every merge id that no longer exists as a distinct author: the
	// ones this run merged, and the ones that were already merged into the keep
	// author when it got there. The failed set is every other id, and it is what a
	// caller needs: a per-id log line is not something a client can act on.
	MergedIDs map[int]bool
	Errors    []string
}

// journalStep is authormerge.Step: one undo-ledger row written BEFORE the write
// it describes, with the function that voids it if that write is refused.
func journalStep(store authorMergeJournalStore, opID string, row *database.OperationChange) (void func() error, err error) {
	return authormerge.Step(store, opID, row)
}

// mergeAuthorsInto folds spec.MergeIDs into spec.KeepID, one author at a time,
// relinking every book (trash included), journaling each write for undo (see
// undo/author_merge.go), deleting the merged author once nothing credits it and
// leaving a tombstone. It is the body of entities.author-merge and of
// ai.author-scan-apply, which must behave the same.
//
// Every write is journaled first. A book whose row cannot be journaled is not
// moved, and the author is then not deleted (a book still credits it); an author
// whose delete row cannot be journaled is not deleted.
//
// canceled is polled between authors; a true return stops the merge and
// cancelled is reported true (what was merged stays merged). step, when not nil,
// is told how many of the ids have been handled.
//
// A merge id whose author is already gone counts as merged only when it was merged
// into THIS keep author: an earlier merge (this run's, or another screen's) did
// it. One merged into a different author fails with that author named, and an id
// with no author and no tombstone is not found. A keep author that is gone fails
// every id: there is nothing to fold them into.
func mergeAuthorsInto(
	ctx context.Context,
	store authorMergeStore,
	opID string,
	spec authorMergeSpec,
	canceled func() bool,
	step func(done, total int),
) (out authorMergeOutcome, cancelled bool) {
	keepID := spec.KeepID
	out.MergedIDs = make(map[int]bool, len(spec.MergeIDs))
	lockBook := holdBookFresh(ctx, store.GetBookByID)

	// The merge-delete is a store capability (database.AuthorMergeDeleter). A
	// store without it cannot remove a merged author without deleting its
	// aliases, so the merge is refused here, before any book is moved; there is
	// no DeleteAuthor fallback.
	if _, ok := database.AsCapability[database.AuthorMergeDeleter](store); !ok {
		out.Errors = append(out.Errors, fmt.Sprintf("nothing merged into author %d: %v", keepID, database.ErrAuthorMergeDeleteUnsupported))
		return out, false
	}

	// GetAuthorByID FOLLOWS the author tombstone: asked for a merged-away id it
	// answers with the author it was merged into. An answer whose ID is not the one
	// asked for therefore means the author is gone.
	keepAuthor, kerr := store.GetAuthorByID(keepID)
	if kerr != nil || keepAuthor == nil || keepAuthor.ID != keepID {
		why := "it no longer exists"
		if kerr != nil {
			why = kerr.Error()
		}
		out.Errors = append(out.Errors, fmt.Sprintf("keep author %d cannot be read, nothing merged: %s", keepID, why))
		return out, false
	}
	for i, mergeID := range spec.MergeIDs {
		if canceled != nil && canceled() {
			return out, true
		}
		// Heartbeat the lease before each author's writes and treat a lost lease as
		// a HARD ABORT: a lapsed lease resumes the scanner, so writing past it means
		// two writers on the same book_authors rows with no gate.
		if spec.Scan != nil && !spec.Scan.RenewScanStandDown(opID) {
			out.Aborted = scanStandDownLostMessage(i, len(spec.MergeIDs))
			out.Errors = append(out.Errors, out.Aborted)
			return out, false
		}
		if mergeID == keepID {
			continue
		}
		mergeAuthor, merr := store.GetAuthorByID(mergeID)
		if merr != nil {
			out.Errors = append(out.Errors, fmt.Sprintf("failed to read author %d: %v", mergeID, merr))
			continue
		}
		if mergeAuthor == nil {
			// Deleted with no tombstone: not found, not merged. Counting it merged would
			// let a suggestion whose author never existed (or was purged) read as done.
			out.Errors = append(out.Errors, fmt.Sprintf("author %d was not found", mergeID))
			continue
		}
		if mergeAuthor.ID != mergeID {
			// Merged away already. Done only if it went into THIS keep author: one
			// merged into somebody else is still not part of this group, and
			// calling it merged would drop a suggestion whose authors are not
			// together (result R1 folds B into A; R2 asks to fold B and D into C).
			if mergeAuthor.ID == keepID {
				out.MergedIDs[mergeID] = true
			} else {
				out.Errors = append(out.Errors, fmt.Sprintf(
					"author %d was already merged into author %d, not author %d", mergeID, mergeAuthor.ID, keepID))
			}
			continue
		}
		mergeAuthorName := mergeAuthor.Name
		// Unlike the series merge there is no "same name, nothing moves" exemption:
		// author names are unique, so a merge always moves a book to a differently
		// named author.
		checkLocks := spec.HonorLocks

		// ForRelink includes the trash: DeleteAuthor below sweeps the
		// merged author out of trashed books' junction rows too, so a
		// trashed book skipped here lost its credit for good.
		books, err := store.GetBooksByAuthorIDForRelinkCore(mergeID)
		if err != nil {
			out.Errors = append(out.Errors, fmt.Sprintf("failed to get books for author %d: %v", mergeID, err))
			continue
		}

		// held: books this merge will not move (a locked author name, or a lock it
		// could not read, which is not an answer of "unlocked"). It is the reason
		// the author is not deleted, and in a preview the reason it is not counted merged.
		lockedBooks, unreadable := 0, 0
		moveFailures := 0
		moveBook := func(book database.BookCore) {
			if checkLocks {
				locks, lerr := database.LoadFieldLocks(store, book.ID)
				if lerr != nil {
					unreadable++
					out.Errors = append(out.Errors, fmt.Sprintf("book %s: not moved off author %d, %v", book.ID, mergeID, lerr))
					return
				}
				if locks.Locked(database.FieldKeyAuthorName) {
					lockedBooks++
					out.Errors = append(out.Errors,
						fmt.Sprintf("book %s: author name is user-locked as %q; not moved to %q (author %d kept)",
							book.ID, mergeAuthorName, keepAuthor.Name, mergeID))
					return
				}
			}
			if spec.DryRun {
				return
			}
			bookAuthors, err := store.GetBookAuthors(book.ID)
			if err != nil {
				moveFailures++
				out.Errors = append(out.Errors, fmt.Sprintf("book %s: credits unreadable, not moved off author %d: %v", book.ID, mergeID, err))
				return
			}
			hasKeep := false
			for _, ba := range bookAuthors {
				if ba.AuthorID == keepID {
					hasKeep = true
					break
				}
			}
			var newAuthors []database.BookAuthor
			for _, ba := range bookAuthors {
				if ba.AuthorID == mergeID {
					if !hasKeep {
						ba.AuthorID = keepID
						newAuthors = append(newAuthors, ba)
						hasKeep = true
					}
				} else {
					newAuthors = append(newAuthors, ba)
				}
			}
			// Journaled first (authormerge.MoveCredits): a book whose row cannot be
			// recorded is not moved, and the primary is repointed only when it
			// names the merged author. Into is the keep row read above, written as
			// the repointed book's denormalized Author so it does not keep naming
			// the merged-away author.
			moved, merr := authormerge.MoveCredits(store, opID, authormerge.CreditMove{
				BookID: book.ID, FromID: mergeID, IntoID: keepID, Into: keepAuthor,
				Before: bookAuthors, After: newAuthors, PrimaryBefore: book.AuthorID,
			})
			if merr != nil {
				moveFailures++
				logger.WarnCtx(ctx, "author merge: book not moved", "book", book.ID, "from_author", mergeID, "err", merr)
				out.Errors = append(out.Errors, fmt.Sprintf("book %s: not moved off author %d: %v", book.ID, mergeID, merr))
				return
			}
			if moved.PrimaryErr != nil {
				// The credits moved but the primary write failed: the book still
				// names the merged author, so it is not deleted.
				moveFailures++
				logger.WarnCtx(ctx, "author merge failed to sync denormalized AuthorID on book", "book", book.ID, "err", moved.PrimaryErr)
			}
			for _, p := range moved.Problems {
				out.Errors = append(out.Errors, fmt.Sprintf("book %s: %s", book.ID, p))
			}
		}
		// moveHeld moves one book under its book lock (internal/booklock),
		// taken before the field-lock check and the credit read so both are
		// read as the move writes them: the author-merge kinds declare
		// PerItem(books) on that promise. try asks without waiting; a book
		// someone else holds reports false and is moved on the second pass.
		moveHeld := func(book database.BookCore, try bool) (done bool) {
			var (
				fresh   *database.Book
				release func()
				lerr    error
			)
			if try {
				rel, ok, terr := booklock.TryHold(ctx, book.ID)
				if terr != nil || !ok {
					if terr == nil || ctx.Err() == nil {
						return false
					}
					lerr = terr
				} else if fresh, lerr = store.GetBookByID(book.ID); lerr != nil || fresh == nil {
					rel()
				} else {
					release = rel
				}
			} else {
				fresh, release, lerr = lockBook(book.ID)
			}
			if lerr != nil {
				moveFailures++
				out.Errors = append(out.Errors, fmt.Sprintf("book %s: not locked, not moved off author %d: %v", book.ID, mergeID, lerr))
				return true
			}
			if fresh == nil {
				// Removed since it was listed: nothing credits mergeID
				// through it any more, and VerifyAuthorUnlinked below
				// re-checks that before the delete.
				return true
			}
			defer release()
			moveBook(fresh.Core())
			return true
		}
		// A preview writes nothing and locks nothing. A live merge moves every
		// book it can take now, then waits for the ones others hold, so one
		// held book does not stall the rest of the author's books behind it.
		var waiting []database.BookCore
		for _, book := range books {
			if spec.DryRun {
				moveBook(book)
				continue
			}
			if !moveHeld(book, true) {
				waiting = append(waiting, book)
			}
		}
		for _, book := range waiting {
			moveHeld(book, false)
		}

		// The loop above skips a book on any read or write failure, so
		// re-check before the delete erases whatever it could not move.
		switch {
		case lockedBooks > 0 || unreadable > 0:
			out.Errors = append(out.Errors, fmt.Sprintf(
				"author %d NOT deleted: %d book(s) have a user-locked author name and %d have a lock that could not be read; they keep it",
				mergeID, lockedBooks, unreadable))
		case spec.DryRun:
			// Nothing was moved, so the unlinked re-check below would always refuse;
			// the lock check above was the only thing that could hold this author.
			out.Merged++
			out.MergedIDs[mergeID] = true
		default:
			if moveFailures > 0 {
				out.Errors = append(out.Errors, fmt.Sprintf("author %d NOT deleted: %d book(s) could not be moved", mergeID, moveFailures))
			} else if err := database.VerifyAuthorUnlinked(store, mergeID); err != nil {
				out.Errors = append(out.Errors, fmt.Sprintf("author %d NOT deleted: %v", mergeID, err))
			} else if mergeFinish(ctx, store, opID, mergeAuthor, keepAuthor, &out) {
				out.Merged++
				out.MergedIDs[mergeID] = true
			}
		}

		if step != nil {
			step(i+1, len(spec.MergeIDs))
		}
	}
	return out, false
}

// scanStandDownLostMessage is what a merge says when its stand-down lease lapsed
// after done of total authors.
func scanStandDownLostMessage(done, total int) string {
	return fmt.Sprintf(
		"scan stand-down lease lost after %d/%d authors; aborting the remaining merges before the library scanner resumes",
		done, total)
}

// holdAuthorMergeStandDown stands the library scanner down for an author-merge
// apply and returns the release to defer. It is the series merge's gate
// (dedup.MergeSeriesOptions.Scan) for the author merge loop, and fails CLOSED the
// same way: without an op id the undo-ledger rows would be unattributable and the
// gate has no holder key, and a scan that will not park refuses the run, so the
// caller writes nothing in either case. The release is always safe to call.
//
// The ops' ConcurrencyKey stays "entities.author-merge", and library.scan's key is
// not touched: the stand-down is the registry's separate interlock against it.
func (s *Server) holdAuthorMergeStandDown(ctx context.Context, opID, reason string) (release func(), err error) {
	if opID == "" {
		return nil, fmt.Errorf(
			"refusing to apply without an operation id: its undo-ledger rows would be unattributable and the scan stand-down is keyed by it")
	}
	release, aerr := s.scanGate().AcquireScanStandDown(ctx, opID, reason)
	if aerr != nil {
		return nil, fmt.Errorf("refusing to apply while a library.scan is running or queued: %w", aerr)
	}
	if release == nil {
		release = func() {}
	}
	return release, nil
}

// mergeFinish journals and merge-deletes one author whose books are all moved,
// and reports whether the author is gone. Its failures are appended to out.
//
// database.MergeDeleteAuthor deletes the author, moves its aliases (pen names)
// onto the keep author under their own ids, and writes the tombstone, in one
// batch: every merge path goes through it, so a pen name of a merged author keeps
// resolving, to the keep author. The row is journaled BEFORE the delete from a
// read of the same facts, then rewritten with what the delete reported under its
// locks (the stored-credits pattern above), so the undo moves back exactly the
// aliases that moved and treats the name entry as the delete found it.
func mergeFinish(ctx context.Context, store authorMergeStore, opID string, from, keep *database.Author, out *authorMergeOutcome) bool {
	del, err := authormerge.MergeDelete(store, opID, *from, *keep)
	if err != nil {
		logger.WarnCtx(ctx, "author merge: the author is not deleted", "author", from.ID, "err", err)
		out.Errors = append(out.Errors, fmt.Sprintf("author %d NOT deleted: %v", from.ID, err))
		return false
	}
	for _, p := range del.Problems {
		out.Errors = append(out.Errors, fmt.Sprintf("author %d: %s", from.ID, p))
	}
	return true
}

// AuthorMergeFailedIDsPrefix opens the list of author ids a failed
// entities.author-merge run did not merge: "<prefix>12 15] of ...". The web lane
// (useAuthorsLane) parses it; change both together.
const AuthorMergeFailedIDsPrefix = "author merge left author ids ["

// unmergedAuthorIDs lists, in request order, the ids that were asked for and
// are still there: not the kept id, not already merged.
func unmergedAuthorIDs(mergeIDs []int, keepID int, mergedIDs map[int]bool) []int {
	var failed []int
	for _, id := range mergeIDs {
		if id != keepID && !mergedIDs[id] {
			failed = append(failed, id)
		}
	}
	return failed
}

func joinInts(ids []int) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.Itoa(id)
	}
	return strings.Join(parts, " ")
}

// resolveProductionAuthorOpID is entities.resolve-production-author.
const resolveProductionAuthorOpID = "entities.resolve-production-author"

// RegisterResolveProductionAuthorOp registers the
// "entities.resolve-production-author" v2 OperationDef.
func (s *Server) RegisterResolveProductionAuthorOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.resolveProductionAuthorDef())
}

// resolveProductionAuthorDef is HEAD's definition of
// entities.resolve-production-author.
func (s *Server) resolveProductionAuthorDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              resolveProductionAuthorOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "entities",
		DisplayName:     "Resolve Production Author",
		Description:     "Attempt to discover real authors for books attributed to a production company via metadata lookups and AI cover analysis.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		// ResumeRequeue (was ResumeDrop, RESUME AUDIT 2026-09-11 (b)): the work list
		// is derived at run time (every book still attributed to the production
		// company), so a re-run after a restart skips the books an earlier attempt
		// resolved. The cost is one more metadata lookup and paid AI cover call per
		// book that failed, bounded to one extra attempt per restart.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: resolveProductionAuthorOpID,
		Permissions:    []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapNetworkGeneric},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p resolveProductionAuthorOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("resolve-production-author: decode params: %w", err)
				}
			}
			h := headEntities{s: s}
			return resolveProductionAuthorCore(ctx, p, resolveProductionAuthorEnv{
				t7Env: t7HeadEnv(reporter, true), Store: h, Writer: h, AI: s.aiParserOrDisabled(),
				LockBook: holdBookSet(ctx, h.GetBookByID, s.applyBookLockSet),
			})
		},
	}
}

// resolveProductionAuthorStore is the reads of entities.resolve-production-author.
type resolveProductionAuthorStore interface {
	GetBooksByAuthorIDWithRoleCore(authorID int) ([]database.BookCore, error)
	GetAuthorByID(id int) (*database.Author, error)
	GetAuthorByName(name string) (*database.Author, error)
	GetBookByID(id string) (*database.Book, error)
}

// resolveProductionAuthorWriter is the writes of entities.resolve-production-author.
type resolveProductionAuthorWriter interface {
	// FetchBookByTitle looks the book up by title alone and applies what it finds
	// (Unattended: a retired book is refused with metafetch.ErrBookRetired).
	FetchBookByTitle(ctx context.Context, bookID string) (*metafetch.FetchMetadataResponse, error)
	// CreateAuthor creates the author a cover analysis found.
	CreateAuthor(name string) (*database.Author, error)
	// AssignPublisher reclassifies the production company as the book's publisher
	// (assignPublisherPreservingRecord).
	AssignPublisher(bookID, publisher string) error
	// AssignResolvedAuthor writes the discovered author (assignResolvedAuthorPreservingRecord).
	AssignResolvedAuthor(bookID string, resolvedAuthorID, prodAuthorID int) error
	// AuthorsResolved drops the caches the run leaves stale.
	AuthorsResolved()
}

// resolveProductionAuthorEnv is what the shared core takes from its shell.
type resolveProductionAuthorEnv struct {
	t7Env
	Store  resolveProductionAuthorStore
	Writer resolveProductionAuthorWriter
	// AI is books' AI layer (Server.aiParserOrDisabled: never nil).
	AI aiParser
	// LockBook locks each book, with the version-group members its apply may
	// write (holdBookSet over applyBookLockSet), for the whole of its resolve.
	LockBook bookLocker
}

// resolveProductionAuthorCore is the body of entities.resolve-production-author,
// shared by HEAD's shell and the native kind. The loop is sequential at HEAD (a
// metadata lookup and a paid vision call per book against daily quotas), and so
// it is here.
func resolveProductionAuthorCore(ctx context.Context, p resolveProductionAuthorOpParams, env resolveProductionAuthorEnv) error {
	authorID := p.AuthorID
	prodAuthorName := p.ProdAuthorName

	books, err := env.Store.GetBooksByAuthorIDWithRoleCore(authorID)
	if err != nil {
		return fmt.Errorf("failed to get books: %w", err)
	}
	env.Log(slog.LevelInfo, fmt.Sprintf("Resolving %d books for production company %q", len(books), prodAuthorName))

	resolved := 0
	failed := 0
	hydrateSkipped := 0
	retiredSkipped := 0
	// joinLeftAlone counts books whose author WAS resolved (the column
	// write landed while they were live) and that were then retired
	// before the join pass: they are resolved books, not skipped ones;
	// only the join was left alone.
	joinLeftAlone := 0
	// unit is one book's resolve, run under its book lock (env.LockBook)
	// with the book as re-read under it.
	unit := func(book database.BookCore) {

		// Try metadata fetch by title only. The op loops over every book
		// credited to the production company and nobody picks one:
		// Unattended, so a retired book is refused.
		resp, fetchErr := env.Writer.FetchBookByTitle(ctx, book.ID)
		if errors.Is(fetchErr, metafetch.ErrBookRetired) {
			// Skipped outright: the AI cover analysis below would
			// otherwise assign an author to the retired book too.
			retiredSkipped++
			return
		}
		if fetchErr == nil && resp != nil && resp.Book != nil && resp.Book.AuthorID != nil {
			// Check if the found author is different from the production company
			newAuthor, _ := env.Store.GetAuthorByID(*resp.Book.AuthorID)
			if newAuthor != nil && !dedup.IsProductionCompany(newAuthor.Name) {
				env.Log(slog.LevelInfo, fmt.Sprintf("Resolved %q → author %q (source: %s)", book.Title, newAuthor.Name, resp.Source))
				// Reclassify production company as publisher. Hydrate the
				// full stored row before the write (see
				// assignPublisherPreservingRecord) so the full-replace
				// UpdateBook cannot wipe Title/FilePath/ratings/etc.
				if book.Publisher == nil || *book.Publisher == "" {
					if err := env.Writer.AssignPublisher(book.ID, prodAuthorName); err != nil {
						if errors.Is(err, errResolveBookRetired) {
							// Merged or trashed since the fetch: the
							// closure read the row under its lock and
							// refused, so nothing was written.
							retiredSkipped++
							return
						}
						env.Log(slog.LevelWarn, fmt.Sprintf("Skipped publisher reclassify for %q (hydrate failed, record left intact): %v", book.Title, err))
						hydrateSkipped++
					}
				}
				resolved++
				return
			}
		}

		// If metadata failed and AI is enabled, try cover art analysis
		aiParser := env.AI
		if aiParser.IsEnabled() && book.FilePath != "" {
			// The fetch above can take seconds, and a fetch that finds
			// nothing never reaches its own retired guard (that runs
			// at commit). Read the row again before the paid vision
			// call: a book merged or trashed meanwhile costs nothing.
			// The write closure below rechecks under the lock for the
			// window that remains after this read.
			current, curErr := env.Store.GetBookByID(book.ID)
			if curErr != nil || current == nil {
				failed++
				env.Log(slog.LevelWarn, fmt.Sprintf("Skipped cover analysis for %q (could not re-read the book: %v)", book.Title, curErr))
				return
			}
			if current.IsRetired() {
				retiredSkipped++
				return
			}
			imgData, mime, imgErr := metadata.ExtractCoverArtBytes(book.FilePath)
			if imgErr == nil && len(imgData) > 0 {
				parsed, aiErr := aiParser.ParseCoverArt(ctx, imgData, mime)
				if aiErr == nil && parsed != nil && parsed.Author != "" && parsed.Confidence != "low" {
					env.Log(slog.LevelInfo, fmt.Sprintf("AI cover analysis for %q found author: %q (confidence: %s)", book.Title, parsed.Author, parsed.Confidence))
					// Look up or create the discovered author. The
					// shared creation gate runs first: a junk AI
					// answer is no answer, and an existing junk row
					// must not be linked either.
					//
					// Known residual: the author row is created here,
					// before the locked write below can refuse a book
					// retired in the meantime. Creating it inside the
					// book's lock would nest an author write in a book
					// stripe for a window of microseconds, so it is not
					// done: a book retired in that window leaves one
					// author row, created from the AI's answer and linked
					// to nothing. No write lands on the book itself.
					var existing *database.Author
					if aiAuthor, why := personname.PrepareAuthorNameForCreation(parsed.Author); why == "" {
						existing, _ = env.Store.GetAuthorByName(aiAuthor)
						if existing == nil {
							existing, _ = env.Writer.CreateAuthor(aiAuthor)
						}
					}
					if existing != nil {
						// Assign the discovered author. Hydrate the full
						// stored row before the AuthorID write (see
						// assignResolvedAuthorPreservingRecord) so the
						// full-replace UpdateBook cannot wipe the record.
						// Fail-closed: on hydrate error nothing is written
						// (neither the Book row nor the join), leaving the
						// book consistently attributed to the production
						// company rather than half-resolved or wiped.
						if err := env.Writer.AssignResolvedAuthor(book.ID, existing.ID, authorID); err != nil {
							if errors.Is(err, errResolveJoinRetired) {
								// The author column was written while the
								// book was live; it was retired before the
								// join pass and only the join was left
								// alone. Resolved, with the skipped join
								// counted on its own line.
								resolved++
								joinLeftAlone++
								return
							}
							if errors.Is(err, errResolveBookRetired) {
								// Retired between the re-read above and
								// one of the two locked passes: refused
								// under the lock, so nothing is written
								// after it retired. A skip, not a failure.
								retiredSkipped++
								return
							}
							env.Log(slog.LevelWarn, fmt.Sprintf("Skipped author resolve for %q (hydrate failed, record left intact): %v", book.Title, err))
							hydrateSkipped++
							failed++
							return
						}
						resolved++
						return
					}
				}
			}
		}

		failed++
		env.Log(slog.LevelDebug, fmt.Sprintf("Could not resolve author for %q", book.Title))
	}
	for i, book := range books {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		env.progress(i, len(books), fmt.Sprintf("Processing %d/%d: %s", i+1, len(books), book.Title))
		// Locked before the lookup and held to the last write: the fetch
		// applies what it finds (a version-group copy included), and the
		// author and publisher writes follow it (the kind declares
		// PerItem(books) on this).
		fresh, release, lerr := env.LockBook(book.ID)
		switch {
		case lerr != nil:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failed++
			env.Log(slog.LevelWarn, fmt.Sprintf("Skipped %q: could not lock the book: %v", book.Title, lerr))
			continue
		case fresh == nil:
			retiredSkipped++
			continue
		}
		func() {
			defer release()
			unit(fresh.Core())
		}()
	}

	env.Writer.AuthorsResolved()

	resultMsg := fmt.Sprintf("Resolved %d/%d books for %q (%d unresolved, %d skipped on hydrate error, %d retired books skipped)", resolved, len(books), prodAuthorName, failed, hydrateSkipped, retiredSkipped)
	if joinLeftAlone > 0 {
		resultMsg += fmt.Sprintf("; %d of the resolved books were retired after their author was written, so their author credits were left alone", joinLeftAlone)
	}
	env.Log(slog.LevelInfo, resultMsg)
	env.progress(len(books), len(books), resultMsg)
	env.summary(resolveAuthorRunSummary(resolved, len(books), failed))
	return nil
}

func (h headEntities) FetchBookByTitle(ctx context.Context, bookID string) (*metafetch.FetchMetadataResponse, error) {
	return h.s.metadataFetchService.FetchMetadataForBookByTitle(ctx, bookID, metafetch.Unattended)
}

func (h headEntities) CreateAuthor(name string) (*database.Author, error) {
	return h.s.Ops().CreateAuthor(name)
}

func (h headEntities) AssignPublisher(bookID, publisher string) error {
	return assignPublisherPreservingRecord(h.s.Ops(), bookID, publisher)
}

func (h headEntities) AssignResolvedAuthor(bookID string, resolvedAuthorID, prodAuthorID int) error {
	return assignResolvedAuthorPreservingRecord(h.s.Ops(), bookID, resolvedAuthorID, prodAuthorID)
}

func (h headEntities) AuthorsResolved() {
	if h.s.dedupCache != nil {
		h.s.dedupCache.Invalidate("author-duplicates")
	}
	h.s.authorsCache.InvalidateAll()
}

func (h headEntities) GetBooksByAuthorIDWithRoleCore(authorID int) ([]database.BookCore, error) {
	return h.s.Ops().GetBooksByAuthorIDWithRoleCore(authorID)
}

func (h headEntities) GetAuthorByID(id int) (*database.Author, error) {
	return h.s.Ops().GetAuthorByID(id)
}

func (h headEntities) GetAuthorByName(name string) (*database.Author, error) {
	return h.s.Ops().GetAuthorByName(name)
}

func (h headEntities) GetBookByID(id string) (*database.Book, error) {
	return h.s.Ops().GetBookByID(id)
}

// resolveProductionAuthorNative is the native books.entities.resolve-production-author
// kind. HEAD runs it only live (no preview).
func (s *Server) resolveProductionAuthorNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(resolveProductionAuthorOpID)
	c := t7Common(s.resolveProductionAuthorDef(), sched)
	c.Effects = t7ApplyPathWrites().PerItem(t7Res(ops.ResBooks, ops.ResMetadataCache)...)
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			if err := t7LiveOnly(rc, kind); err != nil {
				return struct{}{}, err
			}
			p, err := t7DecodeNative[resolveProductionAuthorOpParams](kind, raw)
			if err != nil {
				return struct{}{}, err
			}
			if err := t7NeedStore(kind, deps); err != nil {
				return struct{}{}, err
			}
			w, err := t7NewWriter(kind, deps, rc)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, resolveProductionAuthorCore(rc.Context(), p, resolveProductionAuthorEnv{
				t7Env: t7NativeEnv(rc), Store: deps.Store, Writer: w, AI: s.aiParserOrDisabled(),
				LockBook: holdBookSet(rc.Context(), deps.Store.GetBookByID, s.applyBookLockSet),
			})
		},
	})
}

// errResolveBookRetired is what the resolve-production-author write closures
// return when the row, read under the book's write lock, is retired (trashed or
// merged away). The op counts it as a retired skip, not a failure.
var errResolveBookRetired = errors.New("book retired before the write")

// errResolveJoinRetired is the other half of a two-pass resolution: the book
// was live for the first pass (its AuthorID was written) and retired before
// the second pass would rewrite its author join. The book is a resolved one
// whose join was left alone, so the caller counts it resolved and counts the
// skipped join separately; it is not errResolveBookRetired, which means
// nothing was written.
var errResolveJoinRetired = errors.New("book retired after its author was written, before its author join")

// assignPublisherPreservingRecord reclassifies a production company as the
// book's Publisher WITHOUT wiping the rest of the stored record.
//
// database.Store.UpdateBook is a FULL-REPLACE write: it marshals the whole Book
// passed to it (only seven heavy Description/BookSig* fields are restored from
// the old row). Passing a near-empty literal such as &database.Book{Publisher:…}
// therefore wipes Title, FilePath (which also corrupts the book:path: index),
// AuthorID, ratings, media-info, and everything else. This helper instead goes
// through ModifyBook, which re-reads the current full row under the book's
// write lock and sets only Publisher, so every other field survives the write
// and a column another writer commits meanwhile is not reverted (audit A1#15).
//
// Fail-closed: if the row cannot be read it returns the error and writes
// NOTHING, and a book that no longer exists is reported as not found. A skipped
// publisher tag is far better than a wiped record; the caller counts the skip
// and moves on to the next book.
//
// A row that is retired (trashed or merged away) when the closure reads it is
// refused with errResolveBookRetired and nothing is written: the op runs
// unattended, and the fetch before this write is slow enough for a merge to
// land in between.
func assignPublisherPreservingRecord(store entityAssignStore, bookID, publisher string) error {
	written, err := store.ModifyBook(bookID, func(full *database.Book) error {
		// The fetch that led here took seconds: the book may have been merged
		// away or trashed since. This read is the row under the lock.
		if full.IsRetired() {
			return errResolveBookRetired
		}
		pub := publisher
		full.Publisher = &pub
		return nil
	})
	if err != nil {
		return fmt.Errorf("update book %s publisher: %w", bookID, err)
	}
	if written == nil {
		return fmt.Errorf("hydrate book %s before publisher write: not found", bookID)
	}
	return nil
}

// assignResolvedAuthorPreservingRecord points a book at a newly discovered
// author: it sets the denormalized Book.AuthorID and rewrites the book_authors
// join to drop the production-company author and add the resolved one — WITHOUT
// wiping the rest of the stored record (see assignPublisherPreservingRecord for
// why a bare UpdateBook literal is catastrophic).
//
// Fail-closed: if the row cannot be read or no longer exists it returns the
// error before touching anything, so neither the Book row nor the join is
// written and the book stays consistently attributed to the production company
// (unresolved) rather than half-applied or wiped. The AuthorID write goes
// through ModifyBook, which sets only that column under the book's write lock
// (audit A1#15). The join rewrite itself is best-effort: an error there is
// logged by the caller path but does not roll back the AuthorID write (matching
// prior behavior).
//
// Two locked passes, each deciding on the row it reads under the lock:
//
//  1. ModifyBook sets AuthorID, refusing a retired row.
//  2. A second ModifyBook rechecks the row and, only if it is still live,
//     rewrites the join through ModifyBookAuthors nested inside it (the shape
//     the iTunes enrichment join uses), so the retired check and the join
//     write hold the row's lock together. The join is not rewritten inside the
//     first pass because the store orders equal-position credits by the
//     STORED row's AuthorID, which is still the old one until the first pass
//     commits.
//
// A row retired when the first pass reads it is refused with errResolveBookRetired
// (nothing was written) and the caller counts a retired skip. A row retired
// BETWEEN the passes was resolved: it keeps the AuthorID written while it was
// live, its join is left as it was, and the error is errResolveJoinRetired, so
// the caller counts the book as resolved and the skipped join on its own line.
// The column and the join disagree on that retired row; no write lands on the
// book after it retired.
func assignResolvedAuthorPreservingRecord(store authorAssignStore, bookID string, resolvedAuthorID, prodAuthorID int) error {
	written, err := store.ModifyBook(bookID, func(full *database.Book) error {
		// Refuse a retired row under the lock; the error aborts the write, and
		// the caller returns before the join pass below runs.
		if full.IsRetired() {
			return errResolveBookRetired
		}
		aid := resolvedAuthorID
		full.AuthorID = &aid
		return nil
	})
	if err != nil {
		return fmt.Errorf("update book %s author: %w", bookID, err)
	}
	if written == nil {
		return fmt.Errorf("hydrate book %s before author write: not found", bookID)
	}

	// Rewrite the book_authors join: drop the production-company author, add the
	// resolved author. Best-effort, as before: a failure here is logged but does
	// not fail the resolution (the denormalized AuthorID already points
	// correctly). It is a second locked pass (see the function comment): the row
	// is read again under its lock, and the join is rewritten inside that lock
	// only while the book is still live.
	//
	// The resolved author takes the production company's slot (its position
	// and role) rather than being appended at position 0, which collided
	// with whatever credit already held position 0; a book already crediting
	// the resolved author keeps that one credit.
	retiredAtJoin := false
	var joinErr error
	_, passErr := store.ModifyBook(bookID, func(row *database.Book) error {
		if row.IsRetired() {
			retiredAtJoin = true
			return database.ErrSkipBookWrite
		}
		_, joinErr = store.ModifyBookAuthors(bookID, func(cur []database.BookAuthor) ([]database.BookAuthor, error) {
			return replaceAuthorCredit(bookID, cur, prodAuthorID, resolvedAuthorID), nil
		})
		// The row itself is not rewritten: only the join is.
		return database.ErrSkipBookWrite
	})
	if retiredAtJoin {
		return fmt.Errorf("book %s: %w", bookID, errResolveJoinRetired)
	}
	if passErr == nil {
		passErr = joinErr
	}
	if passErr != nil {
		slog.Warn("resolve-production-author: failed to rewrite book_authors join", "book", bookID, "err", passErr)
	}
	return nil
}

// replaceAuthorCredit returns credits with every credit of fromID removed and
// toID credited once, in the first removed credit's position and role ("author"
// when that role is empty), or after the last position when fromID was not
// credited. A credit of toID already present is kept where it is.
func replaceAuthorCredit(bookID string, credits []database.BookAuthor, fromID, toID int) []database.BookAuthor {
	has := false
	maxPos := -1
	for _, ba := range credits {
		has = has || ba.AuthorID == toID
		if ba.Position > maxPos {
			maxPos = ba.Position
		}
	}
	var out []database.BookAuthor
	placed := has
	for _, ba := range credits {
		if ba.AuthorID != fromID {
			out = append(out, ba)
			continue
		}
		if !placed {
			placed = true
			role := ba.Role
			if role == "" {
				role = "author"
			}
			out = append(out, database.BookAuthor{BookID: bookID, AuthorID: toID, Role: role, Position: ba.Position})
		}
	}
	if !placed {
		out = append(out, database.BookAuthor{BookID: bookID, AuthorID: toID, Role: "author", Position: maxPos + 1})
	}
	return out
}

func authorMergeRunSummary(merged, total int) string {
	return fmt.Sprintf("%d of %d authors merged", merged, total)
}

func resolveAuthorRunSummary(done, total, unresolved int) string {
	return fmt.Sprintf("%d of %d books resolved, %d unresolved", done, total, unresolved)
}
