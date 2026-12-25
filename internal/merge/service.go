// file: internal/merge/service.go
// guid: 7d736d2d-e0df-40bd-9f4b-0a07bc2eb6ae

package merge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audioguard"
	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
	ulid "github.com/oklog/ulid/v2"
)

// ExternalIDReassigner is the subset of external-ID operations that
// Service needs. Satisfied by the concrete store when it implements
// ReassignExternalIDs.
type ExternalIDReassigner interface {
	ReassignExternalIDs(oldBookID, newBookID string) error
}

// AsExternalIDReassigner returns the ExternalIDReassigner if the given
// store, or any store it wraps, implements it, or nil otherwise.
//
// It resolves through database.AsCapability rather than a bare type
// assertion so a decorator that embeds a NARROW interface and exposes the
// full store only through Unwrap (registry.prodSchedulerStore is one) does
// not hide the capability. Both MergeBooks call sites treat nil as "backend
// has no external IDs", so a bare assertion failing through such a wrapper
// would let a merge succeed while leaving the loser's iTunes PID/ASIN
// mappings behind. An opaque decorator (no Unwrap) still resolves to nil.
func AsExternalIDReassigner(s any) ExternalIDReassigner {
	if s == nil {
		return nil
	}
	if eid, ok := database.AsCapability[ExternalIDReassigner](s); ok {
		return eid
	}
	return nil
}

// Service handles merging duplicate books into version groups.
//
// MergeBooks and CombineBooks serialize their read-modify-writes on the
// package-level mergeSerializeMu (see serialize.go), shared with the sibling
// split-book merge path (dedup, via LockMergeRMW) so any two merges are
// mutually exclusive on a shared book row.
type Service struct {
	db           Store
	syncFollower SyncFollower
	// retireUndo reverses the retires linked to a combine's absorbed shells
	// (retire_link.go); nil until SetRetireUndoer.
	retireUndo RetireUndoer
}

// SetSyncFollower overrides the sync-identity follower wired by NewService.
//
// Why a settable field instead of a type assertion at the call site: tests (and
// some production wiring) hand this Service a wrapper that EMBEDS
// database.Store — e.g. serializeProbe in service_concurrent_test.go — and a
// database.AsSyncIdentityStore assertion through such a wrapper returns nil,
// which would silently no-op the whole hook without failing anything. Injecting
// once makes that failure mode explicit.
func (ms *Service) SetSyncFollower(f SyncFollower) {
	ms.syncFollower = f
}

// Result contains the outcome of a merge operation.
type Result struct {
	PrimaryID      string `json:"primary_id"`
	VersionGroupID string `json:"version_group_id"`
	// MergedCount is the number of participant books in the merge, primary
	// INCLUDED. It is not the number of records destroyed — a caller reporting
	// "how many records were soft-deleted" must use SoftDeleted, not this.
	MergedCount int `json:"merged_count"`
	// SoftDeleted is the number of loser records this call actually soft-deleted
	// — the true blast radius. It excludes the primary and any loser that was
	// already soft-deleted (whose cleanup is skipped) or left live by a
	// per-loser error. On a fully successful clean-group merge it is
	// len(participants)-1.
	SoftDeleted int `json:"soft_deleted"`
	// MovedSiblings are the live version-group siblings of the losers that the
	// merge carried into VersionGroupID (see MergeBooks item 6). They stay live
	// and non-primary; nothing else about them changes. Each one records what
	// an undo needs to put it back.
	MovedSiblings []MovedSibling `json:"moved_siblings,omitempty"`
	// SiblingJournalID is the sibling-move journal this merge wrote (set when
	// MovedSiblings is non-empty); UndoSiblingMove takes it.
	SiblingJournalID string `json:"sibling_journal_id,omitempty"`
	// SiblingOperationID is the operation the sibling journal's undo pointer
	// (undo.ChangeTypeMergeSiblingJournal) is journaled under, set with
	// SiblingJournalID: MergeOptions.OperationID, or a correlation id of its
	// own. POST /operations/:id/revert with it puts the siblings back; it does
	// not bring back the merge's losers (they are restored from the trash).
	SiblingOperationID string `json:"sibling_operation_id,omitempty"`
	// GroupPrimaryID is set when the group's primary flag went to a book
	// other than PrimaryID: with no explicit primary and a survivor that is
	// not organized, an organized moved sibling or member of the reused group
	// holds it, so the title stays listed in Audiobookshelf. Empty means
	// PrimaryID holds the flag. Always serialized, so every merge endpoint
	// reports it.
	GroupPrimaryID string `json:"group_primary_id"`
	// HiddenFromABS is set, with the reason, when the book holding the
	// merged group's primary flag (GroupPrimaryID, else PrimaryID) is one
	// Audiobookshelf will not list: ABS lists a group's primary only when it
	// is organized and not quarantined (database.ABSLibraryFilter). Read from
	// the flag holder's row as stored after the merge. The reasons:
	//
	//   - HiddenFromABSITunesSurvivor: no explicit primary; the unorganized
	//     survivor kept the flag because its files carry iTunes persistent
	//     IDs (owner decision 2026-10-05: iTunes wins);
	//   - HiddenFromABSNoOrganizedCandidate: no explicit primary; the
	//     survivor is not organized and no organized copy could take the flag;
	//   - HiddenFromABSExplicitPrimaryNotOrganized: the caller named the
	//     primary and it is not organized;
	//   - HiddenFromABSQuarantined: the flag holder is organized but
	//     quarantined.
	//
	// Logged with the prefix "abs-hidden keep" so these can be listed. Empty
	// when ABS lists the title. Always serialized.
	HiddenFromABS string `json:"hidden_from_abs"`
	// StateHolderID is set when the losers' user state and sync redirect went
	// to a book other than PrimaryID: the flag holder (GroupPrimaryID). Empty
	// means they went to PrimaryID. Always serialized.
	StateHolderID string `json:"state_holder_id"`
}

// FlagOutcome is the part of a Result every merge endpoint reports, the bulk
// ones once per merge: which book survived, which holds the group's primary
// flag and the losers' user state, and whether Audiobookshelf lists it.
type FlagOutcome struct {
	PrimaryID      string `json:"primary_id"`
	VersionGroupID string `json:"version_group_id"`
	GroupPrimaryID string `json:"group_primary_id"`
	HiddenFromABS  string `json:"hidden_from_abs"`
	StateHolderID  string `json:"state_holder_id"`
}

// FlagOutcome returns r's FlagOutcome (the zero value for a nil r).
func (r *Result) FlagOutcome() FlagOutcome {
	if r == nil {
		return FlagOutcome{}
	}
	return FlagOutcome{
		PrimaryID:      r.PrimaryID,
		VersionGroupID: r.VersionGroupID,
		GroupPrimaryID: r.GroupPrimaryID,
		HiddenFromABS:  r.HiddenFromABS,
		StateHolderID:  r.StateHolderID,
	}
}

// MovedSibling is one loser sibling a merge carried into the merge's version
// group: a live book that was in FromGroupID with the loser(s) in WithLosers
// and was not itself named in the merge.
type MovedSibling struct {
	BookID      string `json:"book_id"`
	FromGroupID string `json:"from_group_id"`
	// WasPrimary is the sibling's IsPrimaryVersion exactly as stored before
	// the merge, nil included: readers disagree on what nil means (see the
	// demotion comment in MergeBooksWithOptions), so an undo must restore the
	// pointer, not a boolean.
	WasPrimary *bool `json:"was_primary,omitempty"`
	// WithLosers are the merge's losers that were in FromGroupID, so a
	// per-loser undo record can carry the siblings that left with that loser.
	WithLosers []string `json:"with_losers"`
}

// NewService creates a new Service. The sync-identity follower is wired
// automatically when db supports it (the production *PebbleStore does); stores
// that do not — mocks, and decorators that embed the Store interface rather
// than forwarding capability methods — yield nil and the merge paths simply do
// not touch sync identity. Override with SetSyncFollower.
func NewService(db Store) *Service {
	follower := database.AsSyncIdentityStore(db)
	if follower == nil {
		// Say so out loud. A nil follower silently disables the whole
		// merge-follow hook, and the only way it can happen in production is
		// someone wrapping the concrete store in a decorator that embeds the
		// Store interface — exactly the kind of change whose blast radius is
		// invisible otherwise.
		slog.Warn("merge: store does not implement SyncIdentityStore; merges will NOT carry ABS sync identity or listening progress")
	}
	return &Service{db: db, syncFollower: follower}
}

// SoftDeletedInputError is returned when a merge is asked to include a book
// that is already soft-deleted, either as a loser or as the forced primary.
//
// Why a typed error: the FullScan exact-hash pass and the review lanes call
// MergeBooks in loops and need to tell "this pair is stale, skip it" from "the
// store is broken, stop". Before this guard the soft-delete pre-check lived in
// two of the ~ten callers; a merge that reached here with a soft-deleted
// primary produced a version group whose only primary was a deleted row, and
// the purge job then hard-deleted both sides (dedup bug hunt F2/F4).
type SoftDeletedInputError struct {
	BookID    string
	AsPrimary bool
}

func (e *SoftDeletedInputError) Error() string {
	role := "loser"
	if e.AsPrimary {
		role = "primary"
	}
	return fmt.Sprintf("book %s is soft-deleted and cannot be merged as %s", e.BookID, role)
}

// FilelessPrimaryError is returned when the caller forces a primary that has
// no audio route (HasAudioRoute: no book_file rows AND an empty FilePath)
// while another book in the merge has one. Keeping the file-less book would
// leave the version group's only live member with no route to any audio and
// put the only book that HAS audio on the purge clock (dedup bug hunt F1).
// The caller's choice is refused rather than silently overridden: a user who
// picked the file-less entry should see why it lost.
type FilelessPrimaryError struct {
	PrimaryID   string
	FileBearing []string
}

func (e *FilelessPrimaryError) Error() string {
	return fmt.Sprintf("primary %s has no files on record but %s do; refusing to keep the file-less book",
		e.PrimaryID, strings.Join(e.FileBearing, ", "))
}

// BookNotFoundError is returned when a merge names a book that the store
// cannot load. Callers used to detect this by substring-matching "not found"
// on the error text (three HTTP handlers did); a typed error lets them use
// errors.As and stops a rename of the message from silently turning a 409/404
// into a 500.
type BookNotFoundError struct {
	BookID string
}

func (e *BookNotFoundError) Error() string {
	return fmt.Sprintf("book %s not found", e.BookID)
}

// ProvisionalScanError is returned when a merge participant still has a
// provisional (hash-less) book_file row: a merge decided without a file hash
// rests on title similarity alone, so the service refuses until the book's
// deep scan has run. It is a refusal of the request's timing, not a server
// fault, and is mapped to 409 by the handlers.
type ProvisionalScanError struct {
	BookID string
}

func (e *ProvisionalScanError) Error() string {
	return fmt.Sprintf("book %s is awaiting a full scan and cannot be merged yet; "+
		"run its deep scan first (a merge decided without a file hash rests on "+
		"title similarity alone)", e.BookID)
}

// RefusedBeforeWriteError wraps an error MergeBooksWithOptions returned from its
// read-only phase, before it took the first version-group lock. Everything up to
// that point only reads (the book and file loads, the participant guards, the
// iTunes guard, the election and the version-group resolution), so this error is
// proof that the merge wrote nothing: no book row, no snapshot, no journal.
//
// The error's TYPE is not that proof, which is why this wrapper exists.
// BookNotFoundError and ProvisionalScanError are also raised after the merge has
// begun writing (the per-member re-reads), and a plain failure carries no
// guarantee either; only a failure from this phase is wrapped. A caller that
// closes a provisional undo-journal row on a failed merge (dedup's journaled
// merge) must key on this wrapper and nothing else. errors.As and errors.Is see
// through it to the underlying error.
type RefusedBeforeWriteError struct{ Err error }

func (e *RefusedBeforeWriteError) Error() string { return e.Err.Error() }
func (e *RefusedBeforeWriteError) Unwrap() error { return e.Err }

// IsRefusal reports whether err is one of the service's typed refusals of the
// caller's request — a file-less forced primary, a soft-deleted participant,
// or a participant awaiting its deep scan. These are 409-class: the request
// was understood and declined for a reason the caller can act on. A missing
// book (BookNotFoundError) is deliberately NOT a refusal — it is 404 and, for
// the dedup handler, the signal that a candidate is stale.
func IsRefusal(err error) bool {
	var fileless *FilelessPrimaryError
	var softDeleted *SoftDeletedInputError
	var provisional *ProvisionalScanError
	var shared *SharedAudioPathError
	var unrecorded *audioguard.UnrecordedAudioError
	return errors.As(err, &unrecorded) || errors.As(err, &fileless) || errors.As(err, &softDeleted) || errors.As(err, &provisional) ||
		errors.As(err, &shared) || errors.Is(err, ErrITunesProtected)
}

// IsRetryLater reports whether err is a combine that was refused before it
// absorbed anything, for a reason that passes by itself: the complete list of the
// rows holding a path is not available yet (the library index is still loading),
// or the store gave up on the bulk move of the absorbed books' files because
// other writers kept changing the rows (database.ErrBookFileConflict: it
// re-staged the batch the maximum number of times and wrote nothing). In the
// second case the combine's journal was already open and the survivor's own-file
// attach may have run (settleBusyCombine records it, and a retry finds it done),
// but no absorbed book's file moved. Either way the same request succeeds once
// the cause is gone, so a caller answers it as "retry later", not as a failure.
// A caller that applies a plan in several steps (the review apply) may still
// have to hold the step rather than retry it, because of what an earlier
// part of the step wrote. A CombineIncompleteError is excluded even when it wraps
// the same error: that combine got past its journal and may have written.
func IsRetryLater(err error) bool {
	if _, ok := errors.AsType[*CombineIncompleteError](err); ok {
		return false
	}
	return errors.Is(err, database.ErrOwnershipLookupIncomplete) || errors.Is(err, database.ErrBookFileConflict)
}

// HasAudioRoute reports whether a book row can reach audio at all: it has at
// least one book_file row, or its own FilePath names a file. Both are routes
// the rest of the codebase actually plays through — audio_sample, the M3U
// export, organize and the purge all read book.FilePath for single-file
// books — so a row with a FilePath and no book_file rows is NOT file-less.
// 12,525 prod books (20.4%, census 2026-08-25) have exactly that shape
// because chapter consolidation was disabled when they were scanned; an
// earlier version of this tier called them file-less and demoted every one
// of them below any duplicate that happened to have rows, including iTunes
// ghosts.
//
// On-disk existence is deliberately NOT consulted: 41.8% of prod book_file
// rows had no bytes behind them when this was written, largely from moved
// and unmounted volumes, and a survivor election must not flip on a mount
// that is down for the afternoon.
func HasAudioRoute(b *database.Book, files []database.BookFile) bool {
	return len(files) > 0 || b.FilePath != ""
}

// ElectPrimary picks the index of the book to keep, or -1 if no book is
// eligible. Soft-deleted rows are never eligible. A book with an audio route
// (HasAudioRoute) always beats one with none; inside that tier BookIsBetter
// decides, and an exact tie is broken deterministically (see preferOnTie).
//
// Whether a book is organized deliberately plays no part here (owner decision
// 2026-10-05): audio quality picks the copy a merge keeps, so an unorganized
// high-bitrate m4b is never retired in favour of an organized low-bitrate
// mp3. Organized decides only which live book holds the group's primary flag
// (MergeBooksWithOptions' flag holder).
// filesByID must hold an entry for every book (nil is "no files").
//
// The tier is binary on purpose. Counting files would let a twelve-track mp3
// rip outrank a single-file m4b, which is the opposite of BookIsBetter's
// format rule; the only fact the tier encodes is "this row can reach audio at
// all".
func ElectPrimary(books []*database.Book, filesByID map[string][]database.BookFile) int {
	bestIdx := -1
	for i, b := range books {
		if b.IsSoftDeleted() {
			// A deleted row is never the survivor. Returns -1 if every book
			// is soft-deleted.
			continue
		}
		if bestIdx < 0 {
			bestIdx = i
			continue
		}
		iHas := HasAudioRoute(b, filesByID[b.ID])
		bestHas := HasAudioRoute(books[bestIdx], filesByID[books[bestIdx].ID])
		switch {
		case iHas && !bestHas:
			bestIdx = i
		case iHas == bestHas && preferOnTie(b, books[bestIdx]):
			bestIdx = i
		}
	}
	return bestIdx
}

// preferOnTie reports whether a should be elected over b. BookIsBetter
// decides when it has an opinion; when it has none in either direction (exact
// duplicates tie on every rule — same bytes means same size, bitrate and
// format) the election must not fall back to argument order, because the
// engine passes [scanned, owner] in scan order and a merge that failed after
// its version-group writes is retried with the pair reversed. Argument-order
// ties flipped the primary on that rerun (measured: c primary, rerun → d
// primary, c soft-deleted). So a tie prefers the book that is already the
// group's primary, then the older ULID — the earlier import is the one more
// likely to have been curated.
func preferOnTie(a, b *database.Book) bool {
	if BookIsBetter(a, b) {
		return true
	}
	if BookIsBetter(b, a) {
		return false
	}
	aPrim := a.IsPrimaryVersion != nil && *a.IsPrimaryVersion
	bPrim := b.IsPrimaryVersion != nil && *b.IsPrimaryVersion
	if aPrim != bPrim {
		return aPrim
	}
	return a.ID < b.ID
}

// MergeBooks merges a set of books into a single version group.
//
// Semantics (confirmed 2026-04-11 after an investigation into
// orphaned ITL entries):
//
//  1. Winner is chosen (user-supplied primaryID or auto-picked
//     via BookIsBetter) and given IsPrimaryVersion=true. Losers
//     get IsPrimaryVersion=false and are soft-deleted.
//  2. External IDs (iTunes PIDs, Audible ASINs, etc.) are
//     reassigned from losers to the winner so lookups still
//     resolve to the surviving entity.
//  3. The iTunes library is not touched: iTunes is an import-only
//     source (owner decision 2026-10-07), so no ITL removals are queued.
//  4. Loser DB rows are soft-deleted (MarkedForDeletion=true).
//     They stay recoverable via the existing soft-delete
//     restore flow for at least the retention window.
//  5. Loser files on disk are NOT touched, and neither are
//     the loser's book_file rows: they stay the loser's (its
//     own version). Nothing later removes them — the purge
//     refuses a book that still owns file rows
//     (database.ErrBookOwnsFiles), and the archive sweep that
//     once deleted them was retired on 2026-09-19.
//  6. A live loser's version group is united into the merge's
//     group (owner decision 2026-10-05): the loser's live
//     siblings -- the other live members of the group it was
//     in, not named in the merge -- move into the merge's
//     version group as non-primary versions. They stay live
//     and are NOT soft-deleted; only the named losers are.
//     The group they left has no live member afterwards.
//     Siblings, and every member of a reused group the merge
//     rewrites, get the same scan-state and iTunes-library
//     refusals as participants. Before its first write the
//     merge records the siblings in a sibling-move journal
//     (Result.SiblingJournalID; UndoSiblingMove reverses it), on
//     every path, and records where each emptied group went
//     (group_redirect.go) so a book restored from the trash
//     into it later lands with its family. dedup's journaled
//     merge also names the journal on each loser's entry so
//     UnmergeAuto puts that loser's siblings back.
//  7. The group's primary flag: with an explicit primaryID that
//     book holds it. Without one, the survivor holds it when it
//     is organized; when it is not, an organized moved sibling
//     or reused-group member holds it (Result.GroupPrimaryID),
//     so the title stays listed in Audiobookshelf (owner
//     decision 2026-10-05) -- unless one of the survivor's
//     files carries an iTunes persistent ID, which the ITL
//     clean-up would remove from a non-primary row
//     (Result.HiddenFromABS records that case). The losers'
//     user state and sync redirect follow the flag holder,
//     journaled so an undo reverses it.
//
// If primaryID is empty, the best book is auto-selected by ElectPrimary
// (a book with an audio route beats one without; then BookIsBetter: not an
// iTunes ghost path, curation, M4B, bitrate, size; then a deterministic
// tie-break). Neither organized state nor which copy a user has listening
// state on plays a part (owner decisions 2026-10-05); the losers' state
// follows the flag holder (item 7). If primaryID is provided, that book is set as the primary
// unless it has no audio route while another does (FilelessPrimaryError). A
// soft-deleted participant is refused (SoftDeletedInputError) unless it is a
// loser already in the group this merge resolves to — that is a completed
// merge being replayed, and the replayed loser's row is left exactly as it
// is: no external-ID reroute, no ITL removals, no second soft-delete (only
// the idempotent sync-identity follow re-runs). A book the store has no row
// for is BookNotFoundError; a store failure is returned as itself.
func (ms *Service) MergeBooks(bookIDs []string, primaryID string) (*Result, error) {
	return ms.MergeBooksWithOptions(bookIDs, primaryID, MergeOptions{})
}

// MergeOptions adjusts what MergeBooksWithOptions carries onto the survivor.
type MergeOptions struct {
	// RefuseSharedAudioPaths refuses the merge, before any write, when a live
	// loser's audio path (its FilePath or a book_file path) equals or lies
	// inside one of the survivor's, or the other way round
	// (SharedAudioPathError). A purge with delete-files removes a
	// soft-deleted book's own FilePath and its book_file paths, so retiring
	// such a loser would put audio the survivor reaches on the purge clock.
	// The iTunes heal sets it: the organize-bug duplicates it collapses are
	// the rows most likely to share a folder. Not on by default: two rows at
	// one path are a routine dedup merge, and the purge's own refusal of a
	// book that still owns file rows covers the common shape.
	RefuseSharedAudioPaths bool
	// OperationID is the operation the sibling journal's undo pointer is
	// journaled under (undo_pointer.go), when the merge moves a sibling or
	// hands the flag to a book other than the survivor: the caller's op, so
	// reverting it undoes every merge it made. Empty: a correlation id of its
	// own, returned in Result.SiblingOperationID.
	OperationID string
}

// SharedAudioPathError is MergeOptions.RefuseSharedAudioPaths' refusal.
type SharedAudioPathError struct {
	LoserID    string
	SurvivorID string
	Paths      []string
}

func (e *SharedAudioPathError) Error() string {
	return fmt.Sprintf("loser %s shares audio path(s) %s with survivor %s; a purge with file deletion would remove the kept audio",
		e.LoserID, strings.Join(e.Paths, ", "), e.SurvivorID)
}

// audioPaths is a book's FilePath and its book_file paths, cleaned.
func audioPaths(b *database.Book, files []database.BookFile) []string {
	set := map[string]bool{}
	if b.FilePath != "" {
		set[filepath.Clean(b.FilePath)] = true
	}
	for _, f := range files {
		if f.FilePath != "" {
			set[filepath.Clean(f.FilePath)] = true
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// refuseSharedAudioPaths is the RefuseSharedAudioPaths check.
func refuseSharedAudioPaths(books []*database.Book, filesByID map[string][]database.BookFile, survivorIdx int) error {
	keep := audioPaths(books[survivorIdx], filesByID[books[survivorIdx].ID])
	for i, b := range books {
		if i == survivorIdx || b.IsSoftDeleted() {
			continue
		}
		var shared []string
		for _, lp := range audioPaths(b, filesByID[b.ID]) {
			for _, kp := range keep {
				if pathutil.IsWithin(lp, kp) || pathutil.IsWithin(kp, lp) {
					shared = append(shared, lp)
					break
				}
			}
		}
		if len(shared) > 0 {
			return &SharedAudioPathError{LoserID: b.ID, SurvivorID: books[survivorIdx].ID, Paths: shared}
		}
	}
	return nil
}

// MergeBooksWithOptions is MergeBooks with MergeOptions; MergeBooks is this
// with the zero value.
//
// After a successful merge the surviving primary is marked for the
// identification driver (identification.advance): the merge changed which
// row stands for the book. Both the survivor and the book holding the
// group's primary flag are marked when they differ (the driver re-derives
// and skips a book outside the primary scope). Best effort, after the merge
// lock is released: a failed mark never fails the merge.
func (ms *Service) MergeBooksWithOptions(bookIDs []string, primaryID string, opts MergeOptions) (*Result, error) {
	res, err := ms.mergeBooksWithOptions(bookIDs, primaryID, opts)
	if err == nil && res != nil {
		database.MarkIdentDirtyBestEffort(ms.db, res.PrimaryID, "merge")
		if res.GroupPrimaryID != "" && res.GroupPrimaryID != res.PrimaryID {
			database.MarkIdentDirtyBestEffort(ms.db, res.GroupPrimaryID, "merge")
		}
	}
	return res, err
}

// mergeBooksWithOptions is MergeBooksWithOptions' body.
func (ms *Service) mergeBooksWithOptions(bookIDs []string, primaryID string, opts MergeOptions) (_ *Result, retErr error) {
	// De-duplicate the incoming ID list before anything else. A caller may
	// pass a caller-supplied list straight through (the retired
	// /audiobooks/duplicates/link handler did, until 03-PR12) — if
	// duplicate IDs reach here, the version-group loop below writes that
	// book's row twice, and the LAST write wins. A duplicated primary would
	// get its own IsPrimaryVersion=true immediately overwritten back to
	// false by its second occurrence, while the loser-cleanup loop (which
	// skips only book.ID == resolvedPrimaryID) still treats both occurrences
	// as "the primary" and never soft-deletes it — leaving the book neither
	// primary nor soft-deleted, and the version group with NO live primary.
	// This is the exact corruption class applyBookMergeReroute (#2007 /
	// F6-T10) already guards against by de-duping before calling in, but that
	// guard lived only at that one caller; enforcing it here protects every
	// caller, present and future, regardless of whether it remembers to
	// de-dupe first.
	// Until the version-group locks are taken below, this function only reads, so
	// any error it returns in that span provably wrote nothing and is marked as
	// such (RefusedBeforeWriteError). readOnlyPhase ends on the line before the
	// first lock; keep every write after it. Registered first so it runs last,
	// after the part-way handler below has had its say (that one only fires once
	// membership writes began, which is after the phase ended).
	readOnlyPhase := true
	defer func() {
		if retErr != nil && readOnlyPhase {
			retErr = &RefusedBeforeWriteError{Err: retErr}
		}
	}()

	seen := make(map[string]bool, len(bookIDs))
	deduped := make([]string, 0, len(bookIDs))
	for _, id := range bookIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		deduped = append(deduped, id)
	}
	bookIDs = deduped

	if len(bookIDs) < 2 {
		return nil, fmt.Errorf("need at least 2 book IDs to merge")
	}

	// Serialize the entire read-modify-write against every other merge-family
	// path (MergeBooks / CombineBooks / split-book merge) — see the
	// mergeSerializeMu doc comment. Scoped to the merge itself; nothing
	// slow/blocking runs while it is held.
	mergeSerializeMu.Lock()
	defer mergeSerializeMu.Unlock()

	// Fetch all books
	var books []*database.Book
	for _, id := range bookIDs {
		book, err := ms.db.GetBookByID(id)
		if err != nil {
			// A store failure is NOT "not found": the store returns (nil, nil)
			// for a missing key and a non-nil error only for I/O or a corrupt
			// row. Typing it as not-found would let the dedup handler mark
			// the candidate "merged" for a pair that was never merged.
			return nil, fmt.Errorf("load book %s: %w", id, err)
		}
		if book == nil {
			return nil, &BookNotFoundError{BookID: id}
		}
		books = append(books, book)
	}

	// Validate an explicit primary before anything costs a file read.
	bestIdx := -1
	if primaryID != "" {
		for i, b := range books {
			if b.ID == primaryID {
				bestIdx = i
				break
			}
		}
		if bestIdx < 0 {
			return nil, fmt.Errorf("primary_id %s not in book_ids", primaryID)
		}
	}

	// Refuse soft-deleted participants. GetBookByID returns soft-deleted rows,
	// and every stale index in the system (a file-hash index key, a review candidate
	// written before a manual merge, a queued op) can hand one in. Merging INTO
	// one produces a group whose primary is a deleted row; merging one AS a
	// loser into a DIFFERENT group re-routes its external IDs a second time
	// and drags the live book into that other group. Neither is ever wanted,
	// so this is the chokepoint's job, not each caller's.
	//
	// The one soft-deleted shape that IS allowed: a loser that already belongs
	// to the very group this merge resolves to. That is a completed merge being
	// replayed (a review verdict re-applied, a retried op) — or a version the
	// USER deleted from a group whose live members are now being merged. Either
	// way the per-loser cleanup below is skipped for it (see the loop): the
	// first case already ran it, and the second must not have its external IDs
	// stripped and its 30-day purge clock restarted by a merge it is not part
	// of. It can never be elected or forced primary (ElectPrimary skips
	// soft-deleted rows; the explicit case is refused here).
	//
	// The group this merge resolves to is the SURVIVOR's (resolveVersionGroup,
	// below), and without an explicit primary the survivor is not known until
	// the file-aware election. So this check is in two halves: here, before
	// any file read, a soft-deleted loser is admitted only if its group is one
	// a live participant holds (a necessary condition — the resolved group is
	// always one of those, or a new one); after the election, the admitted
	// ones are checked against the group actually chosen (requireReplayedLosersInGroup).
	liveGroups := map[string]bool{}
	for _, b := range books {
		if !b.IsSoftDeleted() && b.VersionGroupID != nil && *b.VersionGroupID != "" {
			liveGroups[*b.VersionGroupID] = true
		}
	}
	for _, b := range books {
		if !b.IsSoftDeleted() {
			continue
		}
		if b.ID == primaryID {
			return nil, &SoftDeletedInputError{BookID: b.ID, AsPrimary: true}
		}
		if b.VersionGroupID != nil && liveGroups[*b.VersionGroupID] {
			continue
		}
		return nil, &SoftDeletedInputError{BookID: b.ID}
	}

	// Refuse to merge a book whose files have not been content-scanned.
	//
	// A merge picks a winner and soft-deletes the losers. Deciding that without
	// a trustworthy file hash means deciding on title/author similarity alone,
	// and this repo has already MEASURED that dedup collisions in the repoint
	// bucket are frequently genuine duplicate BOOKS rather than false pairs. A
	// bulk operation that silently joins two different books is the same class
	// of data loss the missing-file lane exists to prevent.
	//
	// Enforced here rather than at the callers for the reason the de-dupe guard
	// above gives: a guard that lives at one caller protects one caller. This is
	// the chokepoint every merge path funnels through.
	//
	// Deliberately NOT applied to browsing, playing, or a single manual edit --
	// a user acting on one book can see what they are doing. See
	// docs/design/2026-08-23-staged-library-scan-design.md.
	//
	// Fail CLOSED on a read error: if we cannot tell whether a book is
	// provisional, we do not merge it. The alternative silently reintroduces the
	// hazard on exactly the paths where the store is unhealthy.
	filesByID := make(map[string][]database.BookFile, len(books))
	for _, b := range books {
		files, err := ms.db.GetBookFiles(b.ID)
		if err != nil {
			return nil, fmt.Errorf("cannot verify scan state for book %s, refusing to merge: %w", b.ID, err)
		}
		if database.AnyProvisional(files) {
			return nil, &ProvisionalScanError{BookID: b.ID}
		}
		filesByID[b.ID] = files
	}
	if err := GuardITunesProtectedLoaded(books, filesByID); err != nil {
		return nil, err
	}

	// Survivor election is file-aware (see ElectPrimary). An explicit primary
	// is honored unless it would strand the group's audio: a forced primary
	// with no book_file rows loses to nothing, so refuse rather than keep a
	// row that cannot play while the one that can is soft-deleted onto the
	// purge clock. Merging books that ALL lack file rows is still allowed —
	// there is no audio to lose, and refusing would make the file-less ghost
	// class impossible to tidy until it is repaired.
	//
	// Audio quality alone picks the survivor (owner decision 2026-10-05
	// 13:00). Which copy a user has listening state on no longer counts: that
	// state follows the group's flag holder whichever copy survives (the
	// sync-identity follow below), so preferring the stateful copy only kept
	// a worse recording to save a redirect.
	if bestIdx < 0 {
		bestIdx = ElectPrimary(books, filesByID)
		if bestIdx < 0 {
			// Unreachable after the guard above (a live participant always
			// exists once any soft-deleted one was admitted), kept so a future
			// reordering cannot elect a deleted row. Deliberately NOT a
			// SoftDeletedInputError: books[0] may be live, so that message
			// would be false about it, and the engine treats that type as a
			// benign "stale pair, skip" — an invariant break must not be
			// downgraded to a skipped scan item.
			return nil, fmt.Errorf("no live participant eligible as primary (ids=%v)", bookIDs)
		}
	} else if !HasAudioRoute(books[bestIdx], filesByID[books[bestIdx].ID]) {
		var fileBearing []string
		for _, b := range books {
			// An admitted soft-deleted loser can never be kept, so its route
			// is not a reason to refuse the requested primary.
			if !b.IsSoftDeleted() && HasAudioRoute(b, filesByID[b.ID]) {
				fileBearing = append(fileBearing, b.ID)
			}
		}
		if len(fileBearing) > 0 {
			return nil, &FilelessPrimaryError{PrimaryID: books[bestIdx].ID, FileBearing: fileBearing}
		}
	}

	if opts.RefuseSharedAudioPaths {
		if err := refuseSharedAudioPaths(books, filesByID, bestIdx); err != nil {
			return nil, err
		}
	}

	// The merge's version group is the SURVIVOR's (explicit or elected), so the
	// kept book stays with the versions it already has and the losers join it.
	// It used to be the first live participant with a group in INPUT order, and
	// dedup.book-merge (applyBookMergeReroute) lists the losers before keep_id:
	// on prod 2026-10-05 that moved keep books out of their own groups (away
	// from their organized_source siblings) into a loser's single-member group,
	// leaving every such title with two version groups. Only when the survivor
	// has no group is another participant's group reused; see
	// resolveVersionGroup for that order-independent choice.
	versionGroupID, reusedGroup, err := ms.resolveVersionGroup(books, bestIdx)
	if err != nil {
		return nil, err
	}
	if err := requireReplayedLosersInGroup(books, versionGroupID, reusedGroup); err != nil {
		return nil, err
	}

	// Ordering: this runs AFTER the cheap argument checks above (a bad
	// primary_id should not cost a file read per book) and BEFORE the version
	// group work below, which is where writes begin. Everything between is pure
	// computation.
	// INVARIANT (VG-DOUBLE-PRIMARY): a version group must never have more than
	// one is_primary_version=true member. When we REUSE an existing group ID,
	// ALL current members must be re-evaluated, not just the ones in this
	// call. The primary-flag loop below writes only the books in `books`, so a
	// member that joined the group in a PRIOR merge and is absent from this
	// call would keep its is_primary_version=true and the group would end up
	// with two live primaries — measured on prod 2026-08-11 in 10 of 15
	// sampled groups.
	//
	// Load the pre-existing membership BEFORE any write so a read failure
	// aborts the merge with nothing half-applied. GetBooksByVersionGroup
	// already filters soft-deleted rows, so this is the live membership only;
	// a soft-deleted row still flagged primary is a separate invariant
	// (store_invariants (a)) that this accessor cannot see and this fix does
	// not claim to repair.
	//
	// RACE, partly closed: the read and the writes below run under the
	// version-group locks taken next, which every membership writer and
	// hand-off (regroup apply included) now holds. A flag writer that takes
	// no group lock (reconcile.ElectMissingPrimaries) that adds a primary to
	// this group between the read and the writes can still leave two.
	// Membership lock: every participant's current version group (the
	// no-group sentinel for an ungrouped one) and versionGroupID, in one
	// versionprimary.LockPlannedGroups acquisition under mergeSerializeMu
	// (merge lock, then group stripes, then book locks). Held across the
	// reused group's member read, the left groups' sibling read, the
	// membership writes and the demotions. versionGroupID and leftGroups were
	// planned from the live participants' groups as read at the top of this
	// call, so a participant whose group changed since is refused here
	// (ErrMembershipChanged) before anything is written: otherwise it would
	// leave a group nobody locked, and its siblings would be read from the
	// wrong one. Every left group is a planned participant's group, so its
	// lock is part of this acquisition and its live membership (the siblings
	// read below) cannot change until the release.
	//
	// Soft-deleted participants are planned too: the loop below moves them
	// into versionGroupID as well, so one that changed group since the read
	// would leave a group this merge never planned for.
	ids := make([]string, len(books))
	planned := make(map[string]string, len(books))
	for i := range books {
		ids[i] = books[i].ID
		planned[books[i].ID] = ""
		if books[i].VersionGroupID != nil {
			planned[books[i].ID] = *books[i].VersionGroupID
		}
	}
	readOnlyPhase = false
	unlockGroups, lockedGroups, err := versionprimary.LockPlannedGroups(ms.db, ids, planned, versionGroupID)
	if err != nil {
		return nil, fmt.Errorf("lock version groups for merge: %w", err)
	}
	groupsLocked := true
	releaseGroups := func() {
		if groupsLocked {
			groupsLocked = false
			unlockGroups()
		}
	}
	defer releaseGroups()

	var preExistingMembers []database.Book
	if reusedGroup {
		members, err := ms.db.GetBooksByVersionGroup(versionGroupID)
		if err != nil {
			return nil, fmt.Errorf("failed to load version group %s membership: %w", versionGroupID, err)
		}
		preExistingMembers = members
	}

	// Update all books to share the version group. Winner is
	// marked primary; losers are marked non-primary. We still
	// persist the flag on losers here so the version group is
	// queryable and the relationship survives through the
	// soft-delete call below.
	resolvedPrimaryID := books[bestIdx].ID
	// Groups a live participant is about to LEAVE for versionGroupID. The
	// merge unites each one into versionGroupID (MergeBooks item 6): its live
	// members not named in this call -- the siblings -- move too, so the group
	// is left with no live member and needs no new primary. leftLosers maps
	// each such group to the participants that were in it, for
	// Result.MovedSiblings.
	leftGroups := map[string]bool{}
	leftLosers := map[string][]string{}
	for _, b := range books {
		if !b.IsSoftDeleted() && b.VersionGroupID != nil && *b.VersionGroupID != "" && *b.VersionGroupID != versionGroupID {
			leftGroups[*b.VersionGroupID] = true
			leftLosers[*b.VersionGroupID] = append(leftLosers[*b.VersionGroupID], b.ID)
		}
	}
	// Read every left group's siblings under the locks and BEFORE any write,
	// so a read failure aborts the merge with nothing written. Sorted by group
	// then book ID so the writes (and Result.MovedSiblings) are deterministic.
	//
	// A sibling is a book this merge rewrites, so it gets the pre-write guard
	// for a book whose scan state could be provisional (ProvisionalScanError).
	// It does NOT get the iTunes-library refusal (GuardITunesProtectedLoaded)
	// that a participant gets: the merge writes a sibling's version_group_id
	// and primary flag only (through ModifyBook, below), never a file, a path
	// or a tag, so an iTunes sibling is a database-only change. The owner
	// approved that on 2026-10-22; until then it refused the merge, which is
	// how an iTunes organized_source original sharing a group with its
	// organized copy (the organizer puts them in one group) blocked every
	// merge whose loser was that copy. Each sibling is re-read with
	// GetBookByID: GetBooksByVersionGroup may serve a slim projection, and
	// the journal records the stored flag. Anything added later that moves,
	// renames, retags or deletes a sibling's file must restore the guard.
	var siblings []MovedSibling
	var siblingBooks []*database.Book
	siblingFiles := map[string][]database.BookFile{}
	for _, gid := range slices.Sorted(maps.Keys(leftGroups)) {
		members, err := ms.db.GetBooksByVersionGroup(gid)
		if err != nil {
			return nil, fmt.Errorf("failed to load version group %s membership: %w", gid, err)
		}
		slices.SortFunc(members, func(a, b database.Book) int { return strings.Compare(a.ID, b.ID) })
		for i := range members {
			m := &members[i]
			if seen[m.ID] || m.IsSoftDeleted() {
				continue
			}
			full, err := ms.db.GetBookByID(m.ID)
			if err != nil {
				return nil, fmt.Errorf("load version-group sibling %s: %w", m.ID, err)
			}
			if full == nil {
				return nil, fmt.Errorf("version-group sibling %s of group %s: now missing: %w", m.ID, gid, versionprimary.ErrMembershipChanged)
			}
			if err := versionprimary.CheckMembership(full, gid); err != nil {
				return nil, err
			}
			files, err := ms.db.GetBookFiles(full.ID)
			if err != nil {
				return nil, fmt.Errorf("cannot verify scan state for version-group sibling %s, refusing to merge: %w", full.ID, err)
			}
			if database.AnyProvisional(files) {
				return nil, &ProvisionalScanError{BookID: full.ID}
			}
			siblingBooks = append(siblingBooks, full)
			siblingFiles[full.ID] = files
			siblings = append(siblings, MovedSibling{
				BookID:      full.ID,
				FromGroupID: gid,
				WasPrimary:  full.IsPrimaryVersion,
				WithLosers:  slices.Clone(leftLosers[gid]),
			})
		}
	}
	// The reused group's other live members (not participants). The demotion
	// loop below rewrites every one whose flag is not already an explicit
	// false, and the flag election next may crown one, so each one written
	// gets the same pre-write guard as a sibling (scan state; no iTunes
	// refusal, for the reason given there). Re-read with GetBookByID for the
	// same reason as the siblings.
	// Read and guarded BEFORE the journal write, so a refusal leaves no
	// journal behind.
	var memberBooks []*database.Book
	memberFiles := map[string][]database.BookFile{}
	for i := range preExistingMembers {
		m := &preExistingMembers[i]
		if seen[m.ID] || m.ID == resolvedPrimaryID || m.IsSoftDeleted() {
			continue
		}
		full, err := ms.db.GetBookByID(m.ID)
		if err != nil {
			return nil, fmt.Errorf("load version-group member %s: %w", m.ID, err)
		}
		if full == nil {
			return nil, fmt.Errorf("version-group member %s of group %s: now missing: %w", m.ID, versionGroupID, versionprimary.ErrMembershipChanged)
		}
		if err := versionprimary.CheckMembership(full, versionGroupID); err != nil {
			return nil, err
		}
		files, err := ms.db.GetBookFiles(full.ID)
		if err != nil {
			return nil, fmt.Errorf("cannot verify scan state for version-group member %s, refusing to merge: %w", full.ID, err)
		}
		memberBooks = append(memberBooks, full)
		memberFiles[full.ID] = files
	}

	// Which book holds the group's primary flag. An explicit primaryID always
	// does. Otherwise the survivor does when it is organized; when it is not,
	// an organized live member of the merged group -- a moved sibling or a
	// member of the reused group -- takes the flag, so the title stays listed
	// in Audiobookshelf, which shows a group's primary only when it is
	// organized (database.ABSLibraryFilter; owner decision 2026-10-05). The
	// survivor stays the survivor (it keeps the losers' external IDs and user
	// state); it is only not the flag holder. ElectPrimary chooses among those
	// organized members; an organized copy with no audio route does not take
	// the flag from a survivor that has one.
	//
	// Not when the survivor's files carry an iTunes persistent ID. Nothing
	// writes the iTunes library any more (the ITL writers, and with them
	// itunes.ComputeMergedTrackCleanup, were removed), so this is not about a
	// clean-up taking the track out of iTunes. It is a deliberate preference,
	// kept as it was: the book that owns a live iTunes track stays the one
	// the group lists. It is no longer needed to keep the PID integrity audit
	// (itunes.pid_integrity) truthful: the audit files a PID on a live
	// non-primary version as healthy when its version group has a live primary
	// (a grouped version), and only calls it a stale owner when the group has
	// none, so crowning an organized member over a PID-holding survivor does
	// not misfile that track as a merge orphan. The participant iTunes guard
	// does not cover this either: it refuses files under the iTunes root, and a
	// PID can sit on a file outside it.
	flagHolderID := resolvedPrimaryID
	survivorHasPID := anyITunesPID(filesByID[books[bestIdx].ID])
	if primaryID == "" && !isOrganized(books[bestIdx]) && !survivorHasPID {
		// Only organized books compete; with no explicit organized tier in
		// ElectPrimary any more (survivor choice is audio quality), the
		// organized filter is applied here. One with no audio route never
		// takes the flag from a survivor that has one.
		survivorRoute := HasAudioRoute(books[bestIdx], filesByID[books[bestIdx].ID])
		var cands []*database.Book
		candFiles := map[string][]database.BookFile{}
		consider := func(b *database.Book, files []database.BookFile) {
			if isOrganized(b) && (!survivorRoute || HasAudioRoute(b, files)) {
				cands = append(cands, b)
				candFiles[b.ID] = files
			}
		}
		for _, sb := range siblingBooks {
			consider(sb, siblingFiles[sb.ID])
		}
		for _, mb := range memberBooks {
			consider(mb, memberFiles[mb.ID])
		}
		if idx := ElectPrimary(cands, candFiles); idx >= 0 {
			flagHolderID = cands[idx].ID
		}
	}

	// Why the flag holder may be one Audiobookshelf does not list; whether it
	// is, is decided from its stored row once the merge has written it
	// (absHiddenReason, below).
	hiddenWhy := HiddenFromABSNoOrganizedCandidate
	switch {
	case primaryID != "":
		hiddenWhy = HiddenFromABSExplicitPrimaryNotOrganized
	case survivorHasPID:
		hiddenWhy = HiddenFromABSITunesSurvivor
	}

	// The members the merge would write get the scan-state guard too (no iTunes
	// refusal: see the siblings above). A member already an explicit non-primary
	// that is not crowned is not written, so it is skipped.
	for _, mb := range memberBooks {
		if mb.ID != flagHolderID && mb.IsPrimaryVersion != nil && !*mb.IsPrimaryVersion {
			continue // not written: already an explicit false, and not crowned
		}
		if database.AnyProvisional(memberFiles[mb.ID]) {
			return nil, &ProvisionalScanError{BookID: mb.ID}
		}
	}

	// Journal the sibling move before the first write (see sibling_journal.go):
	// every merge path that moves a sibling leaves an undo record, whether or
	// not its caller journals the merge itself. A journal that cannot be
	// written refuses the merge with nothing changed.
	//
	// The journal is also written when the flag goes to a book other than
	// the survivor and no sibling moves (a reused-group member holds it):
	// the losers' user state then follows the flag holder, and the journal
	// is what an undo reverses that follow from (StateFollows).
	var siblingJournal *SiblingMoveJournal
	// siblingOpID and voidSiblingPointer are the journal's undo pointer: the
	// operation it is under, and the void the refusal path below runs.
	var siblingOpID string
	var voidSiblingPointer func() error
	if len(siblings) > 0 || flagHolderID != resolvedPrimaryID {
		var losersOfMerge []string
		for _, b := range books {
			if b.ID != resolvedPrimaryID {
				losersOfMerge = append(losersOfMerge, b.ID)
			}
		}
		siblingJournal = newSiblingJournal(resolvedPrimaryID, versionGroupID, losersOfMerge, siblings)
		if flagHolderID != resolvedPrimaryID {
			siblingJournal.FlagHolderID = flagHolderID
		}
		if err := ms.putSiblingJournal(siblingJournal); err != nil {
			return nil, fmt.Errorf("refusing to move version-group siblings with no undo record: %w", err)
		}
		// The pointer the operation revert follows (undo_pointer.go). The
		// deferred handler below is not registered yet, so a refusal here
		// marks the journal aborted itself: nothing has moved.
		siblingOpID = UndoOperationID(opts.OperationID)
		var perr error
		voidSiblingPointer, perr = ms.recordJournalPointer(siblingOpID, resolvedPrimaryID, SiblingJournalPointerType, siblingJournal.ID)
		if perr != nil {
			siblingJournal.Status = SiblingJournalAborted
			siblingJournal.LastError = perr.Error()
			if err := ms.putSiblingJournal(siblingJournal); err != nil {
				mlog.Warn("merge: refused merge's sibling-move journal %s not marked aborted: %s",
					logger.SanitizeLogValue(siblingJournal.ID), logger.SanitizeLogValue(fmt.Sprint(err)))
			}
			return nil, fmt.Errorf("refusing to move version-group siblings with no undo pointer: %w", perr)
		}
	}
	// Bookkeeping for the deferred handler below.
	//
	// Refused before the first membership write (a group redirect that could
	// not be written, a CheckMembership mismatch on the first book): nothing
	// moved. The redirects written so far are removed and the journal is
	// marked aborted, so it can never be undone (an undo of a merge that moved
	// nothing could only revert some later move).
	//
	// Failed part-way through the membership writes: a left group may have
	// only some of its live members moved and possibly no primary (its
	// primary may be one that already moved), and the merge's own group may
	// have none either (the flag holder's write may be the one that failed).
	// Each of those groups' flag is handed on after the locks are released
	// (handOffLeftGroups takes them itself), and the journal records the
	// siblings that did move and the error; it stays pending, and undoable.
	//
	// Either way after the first write, the error is returned as a
	// PartialMergeError naming the group, the siblings that moved and the
	// journal. Registered here, after releaseGroups' defer, so it runs first.
	membershipStarted, membershipWritten := false, false
	var movedSiblings []MovedSibling
	var redirected []string
	defer func() {
		switch {
		case !membershipStarted && retErr != nil:
			for _, g := range redirected {
				ClearGroupRedirect(ms.db, g, versionGroupID)
			}
			if siblingJournal != nil {
				siblingJournal.Status = SiblingJournalAborted
				siblingJournal.LastError = retErr.Error()
				if err := ms.putSiblingJournal(siblingJournal); err != nil {
					// Left pending. An undo of it finds every sibling still
					// in its old group (nothing moved), and a later merge
					// that does move one blocks it (requireNoNewerSiblingMove).
					mlog.Warn("merge: refused merge's sibling-move journal %s not marked aborted: %s",
						logger.SanitizeLogValue(siblingJournal.ID), logger.SanitizeLogValue(fmt.Sprint(err)))
				}
			}
			// Nothing moved, so the pointer describes nothing; voided, the
			// revert leaves it out. One that cannot be voided still reverts
			// cleanly: an aborted journal counts already restored.
			if voidSiblingPointer != nil {
				if err := voidSiblingPointer(); err != nil {
					mlog.Warn("merge: refused merge's sibling-move undo pointer (journal %s) not voided: %s",
						logger.SanitizeLogValue(siblingJournal.ID), logger.SanitizeLogValue(fmt.Sprint(err)))
				}
			}
		case membershipStarted && !membershipWritten:
			releaseGroups()
			groups := maps.Clone(leftGroups)
			groups[versionGroupID] = true
			handOffLeftGroups(ms.db, groups)
			if siblingJournal != nil {
				siblingJournal.Moved = siblingIDs(movedSiblings)
				if retErr != nil {
					siblingJournal.LastError = retErr.Error()
				}
				if err := ms.putSiblingJournal(siblingJournal); err != nil {
					mlog.Warn("merge: part-failed merge's sibling-move journal %s not updated with what moved: %s",
						logger.SanitizeLogValue(siblingJournal.ID), logger.SanitizeLogValue(fmt.Sprint(err)))
				}
			}
		}
		if membershipStarted && retErr != nil {
			pe := &PartialMergeError{VersionGroupID: versionGroupID, MovedSiblings: movedSiblings, Err: retErr}
			if siblingJournal != nil {
				pe.SiblingJournalID = siblingJournal.ID
				pe.SiblingOperationID = siblingOpID
			}
			retErr = pe
		}
	}()
	// Record where each group this merge empties went, so a book restored
	// from the trash into it later lands with its family (group_redirect.go).
	// Before the first write, like the journal: a merge that cannot record it
	// is refused.
	if len(leftLosers) > 0 {
		var err error
		redirected, err = ms.putGroupRedirects(leftLosers, versionGroupID, resolvedPrimaryID)
		if err != nil {
			return nil, fmt.Errorf("refusing to empty version group(s) with no trash-restore redirect: %w", err)
		}
	}
	// Every member written below takes the narrowest visibility of the group
	// (visibility.go): whichever row ends up listed, a book the owner hid or
	// marked explicit stays hidden or explicit.
	vis := strictestVisibility(books)
	for i, book := range books {
		isPrimary := book.ID == flagHolderID
		if i != bestIdx && book.IsSoftDeleted() &&
			book.VersionGroupID != nil && *book.VersionGroupID == versionGroupID &&
			book.IsPrimaryVersion != nil && !*book.IsPrimaryVersion && !vis.changes(book) {
			// Replayed loser already carries exactly these values. Under the
			// copy-on-write book_ver: history every UpdateBook is a full
			// snapshot, so an unchanged rewrite is not free.
			continue
		}
		// The in-memory `book` is not set to the new group before the write:
		// it may be the very row the store hands back (a mock, a cache), and
		// the membership check inside ModifyBook must see the stored group.
		// books[i] is replaced with what was stored below.
		//
		// Written through ModifyBook, not UpdateBook(book): `book` was read at
		// the top of this call, and a full-row write of it reverts any
		// non-merge writer (metadata apply, a user edit) that committed to this
		// row since. Only the fields this merge owns are set on the fresh row,
		// and books[i] is replaced with what was stored: the loser-cleanup
		// loop below reads IsSoftDeleted() (MarkedForDeletion) off it, and
		// that must be the row as written, not as read at the top.
		stored, err := ms.db.ModifyBook(book.ID, func(fresh *database.Book) error {
			if g, ok := lockedGroups[fresh.ID]; ok {
				if err := versionprimary.CheckMembership(fresh, g); err != nil {
					return err
				}
			}
			fresh.VersionGroupID = &versionGroupID
			fresh.IsPrimaryVersion = &isPrimary
			vis.tighten(fresh)
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("failed to update book %s: %w", book.ID, err)
		}
		if stored == nil {
			return nil, &BookNotFoundError{BookID: book.ID}
		}
		membershipStarted = true
		books[i] = stored
	}

	// Carry each loser's siblings into versionGroupID as non-primary versions
	// (MergeBooks item 6), except the flag holder when the election above
	// chose a sibling. Only the group and the flag are set, through
	// ModifyBook on the fresh row; the sibling stays live and keeps
	// everything else. CheckMembership re-confirms, under the book's write
	// lock, that it is still in the group it was read from.
	for _, sib := range siblings {
		flag := sib.BookID == flagHolderID
		stored, err := ms.db.ModifyBook(sib.BookID, func(fresh *database.Book) error {
			if err := versionprimary.CheckMembership(fresh, sib.FromGroupID); err != nil {
				return err
			}
			fresh.VersionGroupID = &versionGroupID
			fresh.IsPrimaryVersion = &flag
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("failed to move version-group sibling %s from %s: %w", sib.BookID, sib.FromGroupID, err)
		}
		if stored == nil {
			return nil, &BookNotFoundError{BookID: sib.BookID}
		}
		membershipStarted = true
		movedSiblings = append(movedSiblings, sib)
		mlog.Info("merge: moved loser's version-group sibling %s from %s to %s (primary %s)",
			logger.SanitizeLogValue(sib.BookID), logger.SanitizeLogValue(sib.FromGroupID),
			logger.SanitizeLogValue(versionGroupID), logger.SanitizeLogValue(resolvedPrimaryID))
	}

	// Demote every pre-existing member of a REUSED group that the loop above
	// did not just write. Two independent guards, because the books in this
	// call frequently already carry versionGroupID and are therefore in
	// preExistingMembers too: `seen` is exactly the set of book IDs passed to
	// this call, and resolvedPrimaryID is checked separately so we can never
	// demote the winner and produce a group with ZERO primaries.
	//
	// The election itself is deliberately NOT widened to these books: an
	// explicit primaryID must win (documented MergeBooks semantics), and
	// merge's BookIsBetter rule is not reconcile.electPrimaryFor's
	// earliest-created rule — running a second, disagreeing election here is
	// the bug class this fix exists to remove. The winner is whoever this call
	// elected; everyone else in the group is demoted.
	//
	// nil is NOT false, so a nil member must be rewritten to an explicit false
	// rather than skipped. Only members already storing an explicit false are
	// left alone.
	//
	// Do NOT read that as "nil means primary everywhere" -- an earlier version
	// of this comment said so and it is wrong. The readers disagree, which is
	// the TASK-002/003/004 split:
	//
	//	nil == PRIMARY:      pebble_store.go  `eff := b.IsPrimaryVersion == nil || *b.IsPrimaryVersion`
	//	                     memdb_reads.go   likewise
	//	                     memdb_schema.go  effectiveBoolFieldIndex{Default: true}
	//	nil == NOT primary:  reconcile/elect_primaries.go:150 and :207
	//	                     pebble_store.go  sortVersions
	//	                     storetest/invariants.go
	//
	// This write is correct under BOTH readings -- it is the repair if nil
	// counts as primary, and a harmless no-op if it does not -- which is
	// exactly why it is safe to make while that disagreement is unresolved.
	// It is spelled out because a future reader who trusts one reading will
	// mis-predict what this loop does at the other call sites.
	//
	// The flag holder, when the election above chose a member of the reused
	// group, is crowned here instead of demoted.
	for _, mb := range memberBooks {
		if mb.ID != flagHolderID {
			continue
		}
		crowned, err := ms.db.ModifyBook(mb.ID, func(b *database.Book) error {
			if err := versionprimary.CheckMembership(b, versionGroupID); err != nil {
				return err
			}
			if b.IsPrimaryVersion != nil && *b.IsPrimaryVersion {
				return database.ErrSkipBookWrite
			}
			yes := true
			b.IsPrimaryVersion = &yes
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("failed to make organized version-group member %s primary: %w", mb.ID, err)
		}
		if crowned == nil {
			return nil, &BookNotFoundError{BookID: mb.ID}
		}
	}
	for i := range preExistingMembers {
		member := &preExistingMembers[i]
		if seen[member.ID] || member.ID == resolvedPrimaryID || member.ID == flagHolderID {
			continue
		}
		if member.IsPrimaryVersion != nil && !*member.IsPrimaryVersion {
			continue
		}
		// Written through ModifyBook, never UpdateBook(member): the store
		// re-reads the row under the book's write lock and only
		// IsPrimaryVersion is set on it. That covers both hazards at once --
		// GetBooksByVersionGroup is documented as possibly serving a slim
		// projection (elect_primaries.go:232 says so about this exact
		// accessor; regroup_apply.go:290 and reconcile.go:810 state the same
		// rule for their own writes), and a column another writer commits
		// between a read and a whole-row write would be reverted by it.
		alreadyDemoted := false
		demoted, err := ms.db.ModifyBook(member.ID, func(b *database.Book) error {
			alreadyDemoted = b.IsPrimaryVersion != nil && !*b.IsPrimaryVersion
			if alreadyDemoted {
				return database.ErrSkipBookWrite
			}
			notPrimary := false
			b.IsPrimaryVersion = &notPrimary
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("failed to demote pre-existing version-group member %s: %w", member.ID, err)
		}
		if demoted == nil {
			return nil, fmt.Errorf("failed to load pre-existing version-group member %s for demotion: book not found", member.ID)
		}
		if alreadyDemoted {
			continue
		}
		slog.Info("merge demoted pre-existing version-group member",
			"id", member.ID, "group", versionGroupID, "primary", resolvedPrimaryID)
	}
	membershipWritten = true
	releaseGroups()
	// Backstop: each left group now has no live member, so this is one read
	// per group and writes nothing -- unless a writer that holds no group
	// lock put a book in it meanwhile. The scanner's new-row path is one:
	// scanner.go's CreateBook of a row applySmartVersionLink grouped
	// (version_link.go) runs under the folder+title stripe only, while the
	// sibling links it writes (linkVersionGroup, joinRacedRow) do take the
	// group lock. A row created that way into a group this merge just emptied
	// would otherwise be left with no primary.
	handOffLeftGroups(ms.db, leftGroups)
	siblingJournalID := ""
	if siblingJournal != nil {
		siblingJournalID = siblingJournal.ID
		siblingJournal.Status = SiblingJournalApplied
		siblingJournal.Moved = siblingIDs(movedSiblings)
		if err := ms.putSiblingJournal(siblingJournal); err != nil {
			// The pending journal already names every sibling and is undoable
			// as it stands (UndoSiblingMove accepts pending).
			mlog.Warn("merge: sibling-move journal %s not marked applied: %s",
				logger.SanitizeLogValue(siblingJournal.ID), logger.SanitizeLogValue(fmt.Sprint(err)))
		}
	}

	// --- Per-loser cleanup ---
	//
	// For each non-primary book we:
	//  (b) reassign all external IDs to the winner so future
	//      lookups resolve,
	//  (d) soft-delete the loser so it drops off the default
	//      library view. Its files on disk and its book_file
	//      rows are left alone (see item 5 on MergeBooks).
	// (Steps (a) and (c), collecting the loser's iTunes PIDs and queueing
	// their ITL removals, went with iTunes write-back on 2026-10-07.)
	//
	// Ordering is the repair path: a loser is soft-deleted (d) ONLY after
	// (b) succeeded for it. If (b) fails the loser is left LIVE
	// (still a non-primary member of the group, visible as an extra version)
	// and reported, so a retried merge re-enters this loop for it. Soft-
	// deleting first and warning about a failed reassign would return
	// success with ext_id:* rows still pointing at a deleted book, and the
	// soft-deleted-loser skip below would then make that permanent.
	eidStore := AsExternalIDReassigner(ms.db)
	var loserErrs []error
	softDeleted := 0
	for _, book := range books {
		if book.ID == resolvedPrimaryID {
			continue
		}
		// Admitted soft-deleted loser (see the guard above): already merged
		// away, or deleted by the user. SoftDeleteBook below is NOT
		// idempotent — it rewrites MarkedForDeletionAt, restarting the
		// 30-day retention — and for a user-deleted version
		// ReassignExternalIDs would strip the IDs a RestoreAudiobook brings
		// back. Leave the row exactly as it is. (The sync-identity follow
		// further down is idempotent and still runs for it: a first merge
		// that crashed between SoftDeleteBook and FollowMerge has no other
		// repair path.)
		if book.IsSoftDeleted() {
			slog.Debug("merge: loser already soft-deleted; cleanup skipped", "id", book.ID, "primary", resolvedPrimaryID)
			continue
		}

		// (b) Reassign external IDs to the winner. On failure the loser stays
		// live so the retry re-runs this step; see the ordering note above.
		if eidStore != nil {
			if err := eidStore.ReassignExternalIDs(book.ID, resolvedPrimaryID); err != nil {
				slog.Error("merge: ReassignExternalIDs failed; loser left live for retry",
					"from", book.ID, "to", resolvedPrimaryID, "err", err)
				loserErrs = append(loserErrs, fmt.Errorf("reassign external IDs of loser %s: %w", book.ID, err))
				continue
			}
		}

		// (d) Soft-delete the loser. A failure here is a real failure of
		// the merge: the loser is already a non-primary member of the
		// group, so leaving it live is visible (it shows as an extra
		// version) but it is NOT silently destroyed — SoftDeleteBook no
		// longer falls back to a hard delete. Keep going so the other
		// losers are handled, then report every one that stayed live.
		if err := SoftDeleteBook(ms.db, book.ID); err != nil {
			slog.Error("merge soft-delete failed; loser left live as a non-primary version",
				"id", book.ID, "primary", resolvedPrimaryID, "err", err)
			loserErrs = append(loserErrs, fmt.Errorf("soft-delete loser %s: %w", book.ID, err))
			continue
		}
		softDeleted++
	}
	if len(loserErrs) > 0 {
		return nil, fmt.Errorf("merge into %s applied but %d loser(s) could not be cleaned up and remain live: %w",
			resolvedPrimaryID, len(loserErrs), errors.Join(loserErrs...))
	}

	// --- Sync-identity + progress follow ---
	//
	// Still inside mergeSerializeMu (see the Lock above): that single
	// process-wide lock already makes every merge-family read-modify-write
	// mutually exclusive with every other one, so anything added here is
	// exactly-once with respect to concurrent merges by construction. Do NOT
	// "fix" this by adding per-book-pair partitioning on top — CLAUDE.md's
	// partition-by-book-ID guidance targets whole-library batch loops, not a
	// single already-fully-serialized RMW, and a second scheme could subtly
	// fight this lock.
	//
	// The winner's ULID never changes here (resolvedPrimaryID is an existing
	// book's ID) and losers are only soft-deleted, so the winner's reverse
	// index needs no repoint: this is a loser-only redirect. Kept as its own
	// separately-testable step rather than folded into the loop above.
	// Already-soft-deleted losers are deliberately INCLUDED, unlike in the
	// cleanup loop: FollowMerge is idempotent (RecordSyncMerge returns early
	// on an existing redirect; progress merge keeps the furthest position),
	// and a replay is the only repair for a first merge that crashed after
	// SoftDeleteBook but before this best-effort follow.
	losers := make([]string, 0, len(books)-1)
	for _, book := range books {
		if book.ID != resolvedPrimaryID {
			losers = append(losers, book.ID)
		}
	}
	// Every loser gets a syncID before the follow, so RecordSyncMerge always
	// leaves a redirect from it to the book its state went to (the survivor,
	// or the flag holder when that is another book). A loser no client had
	// seen had none, and RecordSyncMerge records nothing for a book without
	// one: the merge then left no trace of where the loser went (MergeBooks
	// does not set merged_into_book_id, see the doc comment), and a reader
	// asking "what did this retired book become" (merge.ResolveSurvivor for
	// its state; merge.ResolveMergeSurvivor for its work, which corrects a
	// flag-holder redirect to the survivor from the sibling-move journal --
	// the Repairs fragment fixer finishing a run whose survivor a dedup merge
	// retired) could not tell it from a book deleted outright. A mint
	// failure is logged and the merge goes on: that loser is left as it was
	// before this step (no redirect), which readers treat as deleted.
	if ms.syncFollower != nil {
		for _, id := range losers {
			if _, err := ms.syncFollower.MintOrGetSyncID(id); err != nil {
				mlog.Warn("merge: syncID for loser %s not minted; no redirect to %s will be recorded: %s",
					logger.SanitizeLogValue(id), logger.SanitizeLogValue(resolvedPrimaryID), logger.SanitizeLogValue(fmt.Sprint(err)))
			}
		}
	}
	// The losers are already soft-deleted here, so a follow error (a move that
	// failed with NO pending-repair record to hold it) cannot stop the retire;
	// it fails the merge instead, after the group hand-off still runs.
	//
	// The losers' user state (progress, read status) and their sync/ABS-id
	// redirect go to the book Audiobookshelf shows: the flag holder. That is
	// the survivor unless an organized sibling or member holds the flag, and
	// then the follow is journaled per loser on the sibling-move journal
	// (StateFollows), so an undo puts it back (undoSiblingJournal).
	var followErr error
	if siblingJournal != nil && siblingJournal.FlagHolderID != "" {
		followErr = ms.followOntoFlagHolder(siblingJournal, losers)
	} else {
		followErr = FollowMerge(ms.db, ms.syncFollower, resolvedPrimaryID, losers)
	}
	hiddenFromABS, hiddenErr := ms.absHiddenReason(flagHolderID, hiddenWhy)
	if hiddenErr != nil {
		mlog.Warn("merge: could not tell whether Audiobookshelf lists flag holder %s of version group %s: %s",
			logger.SanitizeLogValue(flagHolderID), logger.SanitizeLogValue(versionGroupID), logger.SanitizeLogValue(fmt.Sprint(hiddenErr)))
	}
	if hiddenFromABS != "" {
		mlog.Warn("merge: abs-hidden keep: %s holds the primary flag of version group %s (survivor %s) but Audiobookshelf will not list it: %s",
			logger.SanitizeLogValue(flagHolderID), logger.SanitizeLogValue(versionGroupID),
			logger.SanitizeLogValue(resolvedPrimaryID), hiddenFromABS)
	}

	if followErr != nil {
		return nil, fmt.Errorf("merge into %s applied but users' listening state could not be carried and no repair record was written: %w",
			resolvedPrimaryID, followErr)
	}

	return &Result{
		PrimaryID:          resolvedPrimaryID,
		VersionGroupID:     versionGroupID,
		MergedCount:        len(books),
		SoftDeleted:        softDeleted,
		MovedSiblings:      siblings,
		SiblingJournalID:   siblingJournalID,
		SiblingOperationID: siblingOpID,
		GroupPrimaryID:     groupPrimaryID(flagHolderID, resolvedPrimaryID),
		HiddenFromABS:      hiddenFromABS,
		StateHolderID:      groupPrimaryID(flagHolderID, resolvedPrimaryID),
	}, nil
}

// Result.HiddenFromABS reasons (see Result.HiddenFromABS).
const (
	// HiddenFromABSITunesSurvivor: the survivor kept the flag, unorganized,
	// because its files carry iTunes persistent IDs.
	HiddenFromABSITunesSurvivor = "itunes_survivor_not_organized"
	// HiddenFromABSNoOrganizedCandidate: no explicit primary, the survivor is
	// not organized, and no organized live copy could take the flag.
	HiddenFromABSNoOrganizedCandidate = "no_organized_candidate"
	// HiddenFromABSExplicitPrimaryNotOrganized: the caller named a primary
	// that is not organized.
	HiddenFromABSExplicitPrimaryNotOrganized = "explicit_primary_not_organized"
	// HiddenFromABSQuarantined: the flag holder is organized but quarantined.
	HiddenFromABSQuarantined = "flag_holder_quarantined"
	// HiddenFromABSNotLive: the flag holder's stored row is in the trash
	// (soft-deleted), which Audiobookshelf never lists.
	HiddenFromABSNotLive = "flag_holder_not_live"
	// HiddenFromABSNotPrimary: the flag holder's stored row is explicitly
	// not its group's primary (a concurrent writer moved the flag after the
	// merge wrote it).
	HiddenFromABSNotPrimary = "flag_holder_not_primary"
	// HiddenFromABSNotListed: the row fails ABSLibraryFilter for a reason
	// none of the above names. Never "" for a row ABS does not list.
	HiddenFromABSNotListed = "flag_holder_not_listed"
)

// absHiddenReason is Result.HiddenFromABS: "" when Audiobookshelf lists the
// flag holder's stored row as its group's primary (database.ABSLibraryFilter),
// else why not. notOrganizedWhy is the reason to give when the holder is not
// organized, which only the merge's own choice can explain. An unreadable or
// missing row is reported as an error and "" (unknown is not "hidden").
func (ms *Service) absHiddenReason(holderID, notOrganizedWhy string) (string, error) {
	b, err := ms.db.GetBookByID(holderID)
	if err != nil {
		return "", fmt.Errorf("read flag holder %s: %w", holderID, err)
	}
	if b == nil {
		return "", fmt.Errorf("flag holder %s: no row", holderID)
	}
	if database.ABSLibraryFilter().Matches(b) {
		return "", nil
	}
	// Every branch below returns a reason: the filter said ABS does not list
	// the row, so "" (listed) would be wrong whatever the cause.
	switch {
	case b.IsSoftDeleted():
		return HiddenFromABSNotLive, nil
	case !isOrganized(b):
		if notOrganizedWhy == "" {
			return HiddenFromABSNotListed, nil
		}
		return notOrganizedWhy, nil
	case b.QuarantinedAt != nil:
		return HiddenFromABSQuarantined, nil
	case b.IsPrimaryVersion != nil && !*b.IsPrimaryVersion:
		// A nil flag counts as primary (ABSLibraryFilter), so only an
		// explicit false is this reason.
		return HiddenFromABSNotPrimary, nil
	default:
		return HiddenFromABSNotListed, nil
	}
}

// otherGroupPrimary is CombineJournal.SurvivorGroupPrimary: the main version of
// the survivor's group before the combine, when that is a book the combine does
// not touch; else empty.
func (ms *Service) otherGroupPrimary(survivor *database.Book, combined map[string]bool) (string, error) {
	if survivor.VersionGroupID == nil {
		return "", nil
	}
	id, err := versionprimary.IncumbentExcept(ms.db, *survivor.VersionGroupID, "")
	if err != nil {
		return "", fmt.Errorf("combine refused: main version of the kept book's group: %w", err)
	}
	if combined[id] {
		return "", nil
	}
	return id, nil
}

// reportCombineListing sets res.HiddenFromABS when Audiobookshelf does not list
// the survivor, and warns when the main-version flag is the cause. A survivor
// that is not organized (or is quarantined) was not listed before the combine
// either, so that is reported in the field only. Best-effort: the combine has applied, so a read
// that fails is logged and reported as nothing.
func (ms *Service) reportCombineListing(survivorID string, journal *CombineJournal, res *CombineResult) {
	why, err := ms.absHiddenReason(survivorID, "")
	if err != nil {
		mlog.Warn("combine: could not check whether Audiobookshelf lists the survivor: %s", logger.SanitizeLogValue(fmt.Sprint(err)))
		return
	}
	if why == "" {
		return
	}
	res.HiddenFromABS = why
	mlog.Info("combine: abs-hidden survivor=%s reason=%s", logger.SanitizeLogValue(survivorID), why)
	if why != HiddenFromABSNotPrimary {
		return
	}
	msg := "Audiobookshelf does not show the combined book: it is not marked as the main version."
	if b, err := ms.db.GetBookByID(survivorID); err == nil && b != nil && b.VersionGroupID != nil {
		switch other, err := versionprimary.IncumbentExcept(ms.db, *b.VersionGroupID, survivorID); {
		case err != nil:
			mlog.Warn("combine: could not read the survivor's group: %s", logger.SanitizeLogValue(fmt.Sprint(err)))
		case other != "":
			msg = fmt.Sprintf("Audiobookshelf shows another version of this title (%s), not the combined book.", other)
		default:
			msg = "Audiobookshelf does not show the combined book: its group has no main version. A file record whose file is gone stops one from being picked."
		}
	}
	journal.Warnings = append(journal.Warnings, msg)
	res.Warnings = append(res.Warnings, msg)
}

// groupPrimaryID is Result.GroupPrimaryID: the flag holder when it is not the
// survivor, else empty.
func groupPrimaryID(flagHolderID, survivorID string) string {
	if flagHolderID == survivorID {
		return ""
	}
	return flagHolderID
}

// isOrganized reports library_state=organized, the state Audiobookshelf
// requires of a group's primary (database.ABSLibraryFilter).
func isOrganized(b *database.Book) bool {
	return b.LibraryState != nil && *b.LibraryState == "organized"
}

func anyITunesPID(files []database.BookFile) bool {
	for _, f := range files {
		if strings.TrimSpace(f.ITunesPersistentID) != "" {
			return true
		}
	}
	return false
}

func siblingIDs(sibs []MovedSibling) []string {
	out := make([]string, 0, len(sibs))
	for _, s := range sibs {
		out = append(out, s.BookID)
	}
	return out
}

// PartialMergeError is returned by MergeBooksWithOptions for an error after
// its first membership write: something changed. It carries what a caller
// needs to see or undo that change. Error() is the underlying error's text and
// Unwrap returns it, so errors.As on the underlying type still works.
type PartialMergeError struct {
	// VersionGroupID is the merge's group.
	VersionGroupID string
	// MovedSiblings are the siblings whose move into VersionGroupID landed.
	MovedSiblings []MovedSibling
	// SiblingJournalID is the sibling-move journal (UndoSiblingMove), when
	// the merge planned to move any sibling.
	SiblingJournalID string
	// SiblingOperationID is the operation the journal's undo pointer is
	// under (Result.SiblingOperationID): reverting it puts back what moved.
	SiblingOperationID string
	Err                error
}

func (e *PartialMergeError) Error() string { return e.Err.Error() }
func (e *PartialMergeError) Unwrap() error { return e.Err }

// CombineIncompleteError is a combine that failed after its undo pointer was
// journaled. It may have changed the library before it stopped (moved files,
// retired absorbed books); its journal is left Pending and names every step
// that ran, so reverting OperationID (POST /operations/:id/revert) undoes
// exactly those. A caller that shows the failure should show the id too.
type CombineIncompleteError struct {
	// JournalID is the combine journal (GET /merge/combine-journal lists it).
	JournalID string
	// OperationID is the operation the journal's undo pointer is under.
	OperationID string
	Err         error
}

// Error names the journal and the operation as well as the cause: a caller
// that only wraps or logs the error (the regroup apply's item error, a review
// apply's log line) otherwise lost the one handle that undoes what ran
// (round-4 review N6).
func (e *CombineIncompleteError) Error() string {
	return fmt.Sprintf("combine stopped part-way (journal %s, operation %s; revert the operation to undo what it did): %v",
		e.JournalID, e.OperationID, e.Err)
}
func (e *CombineIncompleteError) Unwrap() error { return e.Err }

// settleBusyCombine closes the journal of a combine whose bulk move of the
// absorbed books' files was refused as busy (database.ErrBookFileConflict:
// the store re-staged the batch the maximum number of times and wrote nothing).
// Nothing of the absorbed books was touched, so the journal is rewritten to
// name only what did run (the survivor's own-file attach, which a retry finds
// already done) and is marked Applied, like a combine refused before its first
// write; a revert of its operation then undoes just that attach. The returned
// error wraps the store's, is not a *CombineIncompleteError (clearing
// *incomplete keeps the deferred wrapper in CombineBooksWithOptions from adding
// it), and says to try again: the same request succeeds once the rows settle.
// If the journal cannot be rewritten, the combine stays Pending and incomplete,
// and the error says so.
func (ms *Service) settleBusyCombine(journal *CombineJournal, incomplete **CombineIncompleteError, survivorID string, cause error) error {
	journal.Absorbed, journal.SurvivorOwnFiles = nil, nil
	journal.Status = CombineJournalApplied
	journal.Warnings = append(journal.Warnings, fmt.Sprintf("refused before moving any absorbed file: %v", cause))
	if err := ms.putCombineJournal(journal); err != nil {
		mlog.Error("combine busy but its pending journal was not settled journal=%s survivor=%s err=%s",
			journal.ID, logger.SanitizeLogValue(survivorID), logger.SanitizeLogValue(fmt.Sprint(err)))
		return fmt.Errorf("move files -> %s: %w (journal %s could not be settled and is left %s: %v)", survivorID, cause, journal.ID, CombineJournalPending, err)
	}
	*incomplete = nil
	return fmt.Errorf("combine refused: the files to move onto %s are being changed by another writer; nothing was absorbed, try again later: %w", survivorID, cause)
}

// resolveVersionGroup picks the version group a merge's books end up in, and
// whether it is an existing group (reused) rather than a new one.
//
//  1. The survivor's group, when it has one. "Link as versions" keeps the
//     chosen book where it is: its existing versions (an organized_source
//     copy, a prior merge's members) stay its siblings, and the losers join
//     them. A live loser's OTHER group members (its siblings) follow it into
//     this group as non-primary versions, and the group it leaves is left
//     with no live member (MergeBooks item 6; MergeBooksWithOptions moves
//     them).
//  2. Otherwise the live participants' group with the most live members, so
//     the fewest books change group (every other live participant's group is
//     moved into it, siblings included); a tie goes to the smallest group ID. Deliberately NOT input order: callers order their
//     IDs arbitrarily (applyBookMergeReroute puts the losers first), and a
//     choice that depends on it is how the 2026-10-05 split happened.
//  3. A new group when no live participant has one.
//
// Soft-deleted participants' groups are never candidates: such a group is
// whatever merge already consumed that book, and letting it choose is how a
// stale pair pulled a live book into an unrelated version group. The member
// counts are read before the group locks are taken, so a concurrent writer can
// change them; they only rank candidates, and the membership the merge
// actually relies on is re-checked under the locks (LockPlannedGroups). A read
// error fails the merge before anything is written.
func (ms *Service) resolveVersionGroup(books []*database.Book, survivorIdx int) (string, bool, error) {
	if s := books[survivorIdx]; s.VersionGroupID != nil && *s.VersionGroupID != "" {
		return *s.VersionGroupID, true, nil
	}
	best, bestCount := "", -1
	counted := map[string]bool{}
	for _, b := range books {
		if b.IsSoftDeleted() || b.VersionGroupID == nil || *b.VersionGroupID == "" {
			continue
		}
		gid := *b.VersionGroupID
		if counted[gid] {
			continue
		}
		counted[gid] = true
		members, err := ms.db.GetBooksByVersionGroup(gid)
		if err != nil {
			return "", false, fmt.Errorf("count live members of version group %s: %w", gid, err)
		}
		if n := len(members); n > bestCount || (n == bestCount && gid < best) {
			best, bestCount = gid, n
		}
	}
	if best != "" {
		return best, true, nil
	}
	return ulid.Make().String(), false, nil
}

// requireReplayedLosersInGroup is the second half of MergeBooksWithOptions'
// soft-deleted guard: a soft-deleted loser is admitted only when it already
// belongs to the group the merge resolved to (a replayed merge, or a version
// the user deleted from that group). The first half admitted any soft-deleted
// loser in some live participant's group, before the survivor was known.
func requireReplayedLosersInGroup(books []*database.Book, versionGroupID string, reusedGroup bool) error {
	for _, b := range books {
		if !b.IsSoftDeleted() {
			continue
		}
		if reusedGroup && b.VersionGroupID != nil && *b.VersionGroupID == versionGroupID {
			continue
		}
		return &SoftDeletedInputError{BookID: b.ID}
	}
	return nil
}

// handOffLeftGroups runs versionprimary.EnsureSinglePrimary on each group a
// merge participant left. Best-effort: the merge has committed, and a group
// the hand-off cannot repair (a read error, or a held decision) is left for
// version-group-primary-repair, which is what happened to every such group
// before this ran. No probe: the chapter table ranks, which restores the
// one-primary invariant without an ffprobe per merge.
func handOffLeftGroups(store Store, groups map[string]bool) {
	env := versionprimary.Env{RootDir: libroot.Dir()}
	for gid := range groups {
		res, err := versionprimary.EnsureSinglePrimary(context.Background(), store, gid, env)
		if err != nil {
			mlog.Warn("merge: primary hand-off in left group %s failed: %v", logger.SanitizeLogValue(gid), err)
			continue
		}
		if len(res.Writes) > 0 {
			mlog.Info("merge: left group %s primary is now %s (%s)",
				logger.SanitizeLogValue(gid), logger.SanitizeLogValue(res.PrimaryID), res.Outcome)
		}
	}
}

// CombineResult is the outcome of a CombineBooks call.
type CombineResult struct {
	PrimaryID  string `json:"primary_id"`
	FilesMoved int    `json:"files_moved"`
	// BooksDeleted counts absorbed books SOFT-deleted by the combine. The wire
	// key keeps its old name for API compatibility; the books are recoverable
	// via UndoCombine(JournalID) until the purge job removes them.
	BooksDeleted int `json:"books_deleted"`
	// JournalID is the combine's undo journal (GET /api/v1/merge/combine-journal
	// lists it). Revert OperationID to undo the combine; POST
	// /api/v1/merge/undo/:journal_id, which used to take this id, answers 410
	// Gone (01-P81h).
	JournalID string `json:"journal_id,omitempty"`
	// JournalPending is set when the combine applied but its journal could
	// not be marked applied: it stays Pending, naming every step that ran
	// (the combine journals each one), so reverting OperationID still
	// replays it. The value is the write error.
	JournalPending string `json:"journal_pending,omitempty"`
	// Warnings name what the combine did not do that the caller asked for
	// (an override skipped because its undo could not be journaled).
	Warnings []string `json:"warnings,omitempty"`
	// HiddenFromABS is why Audiobookshelf does not list the survivor (one of
	// the HiddenFromABS* reasons), empty when it does. Warnings says the same
	// in words.
	HiddenFromABS string `json:"hidden_from_abs,omitempty"`
	// OperationID is the operation the combine's undo pointer
	// (undo.ChangeTypeMergeCombineJournal) is journaled under:
	// CombineOptions.OperationID, or a correlation id of its own. POST
	// /operations/:id/revert with it undoes the combine.
	OperationID string `json:"operation_id,omitempty"`
}

// CombineOptions tunes CombineBooksWithOptions.
type CombineOptions struct {
	// OperationID is the operation the combine's undo pointer is journaled
	// under (undo_pointer.go): the caller's op, so reverting it undoes every
	// combine it made. Empty: a correlation id of its own, returned in
	// CombineResult.OperationID.
	OperationID string
	// Context, when set, bounds how long the combine holds the merge lock (the
	// op's timeout, or the server shutting down). It is honoured at two
	// points, and never at one where stopping would strand a book:
	//
	//   - before the first write: a context already done refuses the combine
	//     with nothing journaled or changed (a plain error, not a
	//     *CombineIncompleteError);
	//   - between the absorbed books, but only for a book whose files the
	//     bulk move did NOT take. That move is one write and is not
	//     interruptible, and it leaves every absorbed book that had files with
	//     none of them until the per-book loop retires it, so every such book
	//     is still finished (its progress followed, its shell retired) after
	//     the context ends. The books the move did not touch are left exactly
	//     as they were and dropped from the journal.
	//
	// A stop therefore leaves every absorbed book either fully combined or
	// untouched, never live with no files. It returns a
	// *CombineIncompleteError wrapping the context's error, the journal left
	// Pending (reverting the operation puts back what ran); the aggregate
	// recompute and version-group hand-off still run, the metadata override
	// does not. nil never stops.
	Context context.Context
}

// CombineOverride holds optional metadata fields to apply to the survivor book
// after all files have been reassigned. Only non-empty strings take effect;
// omitting a field leaves the survivor's existing value untouched.
type CombineOverride struct {
	Title    string `json:"title,omitempty"`
	Author   string `json:"author,omitempty"`
	Narrator string `json:"narrator,omitempty"`
}

// CombineBooks combines several books into ONE multi-file book — distinct from
// MergeBooks, which links them as alternate VERSIONS in a version group. Every
// selected book's audio files become real BookFiles on the survivor, and the
// absorbed shells are SOFT-deleted and journaled so the combine can be undone
// (UndoCombine, combine_journal.go). This is the manual analogue of the
// shattered-book heal (applyFSRegroup): use it to reassemble tracks that were
// imported as one book per file (e.g. an untagged folder of chapters).
//
// Why soft-delete: an approved review-queue "combine" or "duplicate-of" runs
// this with no human at the keyboard for the specific rows, and a hard delete
// made every such approval permanent. The journal is written BEFORE the first
// mutation; if it cannot be written the combine is refused, because an
// irreversible combine with no undo key is worse than no combine at all (the
// same rule dedup.MergeBooksJournaled follows).
//
// DB-only: files stay where they are on disk (most shattered sets are already in
// one folder). Run organize afterward to physically co-locate if desired.
//
// override is optional: non-empty fields overwrite the survivor's metadata after
// the combine. Leave it nil or empty to keep the survivor's existing metadata.
func (ms *Service) CombineBooks(bookIDs []string, primaryID string, override *CombineOverride) (*CombineResult, error) {
	return ms.CombineBooksWithOptions(bookIDs, primaryID, override, CombineOptions{})
}

// CombineBooksWithOptions is CombineBooks with options. Right after the
// Pending journal is written, and before the first mutation, it journals the
// pointer POST /operations/:id/revert follows to that journal
// (undo_pointer.go); a pointer that cannot be written refuses the combine.
//
// Once the pointer is written, every error is a *CombineIncompleteError
// carrying the journal and operation ids: the combine may have changed the
// library before it stopped, and reverting that operation undoes what it did.
func (ms *Service) CombineBooksWithOptions(bookIDs []string, primaryID string, override *CombineOverride, opts CombineOptions) (_ *CombineResult, retErr error) {
	// Set once the undo pointer is journaled; from then on a failure hands the
	// caller the ids it needs to undo whatever ran.
	var incomplete *CombineIncompleteError
	defer func() {
		if retErr != nil && incomplete != nil {
			incomplete.Err = retErr
			retErr = incomplete
		}
	}()
	if len(bookIDs) < 2 {
		return nil, fmt.Errorf("need at least 2 books to combine")
	}
	if primaryID == "" {
		return nil, fmt.Errorf("primary_id is required for combine")
	}

	// Serialize the entire read-modify-write against every other merge-family
	// path (MergeBooks / CombineBooks / UndoCombine / split-book merge).
	// CombineBooks has callers outside any one op's concurrency key (the review
	// queue calls it directly), so two combines — or a combine racing a
	// MergeBooks on a shared book — can
	// otherwise interleave GetBookByID -> MoveBookFilesToBook ->
	// ReassignExternalIDs -> soft-delete -> UpdateBook and corrupt the same way
	// #1930 fixed for MergeBooks. Scoped to the combine itself; only local DB
	// work runs while it is held. (CombineBooks never calls MergeBooks or
	// the split-book merge, so the non-reentrant mutex is taken exactly once.)
	mergeSerializeMu.Lock()
	defer mergeSerializeMu.Unlock()

	survivor, err := ms.db.GetBookByID(primaryID)
	if err != nil {
		return nil, fmt.Errorf("load book %s: %w", primaryID, err)
	}
	if survivor == nil {
		return nil, &BookNotFoundError{BookID: primaryID}
	}
	// Validate all IDs up front so a bad ID aborts before any mutation.
	seen := map[string]bool{}
	books := make(map[string]*database.Book, len(bookIDs))
	for _, id := range bookIDs {
		if seen[id] {
			return nil, fmt.Errorf("duplicate book id %s", id)
		}
		seen[id] = true
		b, err := ms.db.GetBookByID(id)
		if err != nil {
			return nil, fmt.Errorf("load book %s: %w", id, err)
		}
		if b == nil {
			return nil, &BookNotFoundError{BookID: id}
		}
		// A soft-deleted participant is refused, as MergeBooks refuses it. It
		// is already merged away or trashed; combining it would re-stamp its
		// MarkedForDeletionAt (restarting retention) and journal an undo that
		// "restores" a book the user had deleted.
		if b.IsSoftDeleted() {
			return nil, &SoftDeletedInputError{BookID: id, AsPrimary: id == primaryID}
		}
		books[id] = b
	}
	if !seen[primaryID] {
		return nil, fmt.Errorf("primary_id %s not in book_ids", primaryID)
	}
	if err := GuardITunesProtected(ms.db, bookIDs); err != nil {
		return nil, err
	}

	// The one point where a done context refuses the whole combine: nothing has
	// been journaled or written yet (see CombineOptions.Context).
	if opts.Context != nil {
		if err := opts.Context.Err(); err != nil {
			return nil, fmt.Errorf("combine not started: %w", err)
		}
	}

	res := &CombineResult{PrimaryID: primaryID}
	eidStore := AsExternalIDReassigner(ms.db)

	// Users are listed once so each FollowMerge's progress drain can be
	// snapshotted for undo. Household-scale, not library-scale. Listed with
	// or without a sync layer: the follow drains progress either way, and no
	// progress moves without its undo journal (fail closed on a nil
	// syncFollower, which only a test wiring or a capability-hiding store
	// decorator produces).
	users, err := ms.db.ListUsers()
	if err != nil {
		return nil, fmt.Errorf("list users for combine journal: %w", err)
	}

	// --- Journal, before the first mutation ---
	// StepJournaled: the journal is re-written after every step below
	// (each soft-delete, the before-snapshot of each progress follow) and
	// ahead of every file row the combine creates or reattaches, so a combine
	// stopped part-way by an error or a crash leaves a Pending journal that
	// names everything that ran, and UndoCombine replays exactly that. What
	// it lists but never ran (a planned file move, an id reassignment) is
	// left where it already is by the undo's replay tolerance.
	journal := &CombineJournal{
		ID:             ulid.Make().String(),
		Status:         CombineJournalPending,
		CreatedAt:      time.Now().UTC(),
		SurvivorID:     primaryID,
		ITunesRemovals: []string{},
		StepJournaled:  true,
		// Until the per-book loop completes, nothing can have renumbered the
		// survivor's own rows (the regroup apply stamps play order only once
		// CombineBooks returns).
		SurvivorNumbering: SurvivorNumberingUntouched,
	}
	if journal.SurvivorGroupPrimary, err = ms.otherGroupPrimary(books[primaryID], seen); err != nil {
		return nil, err
	}
	ownFiles, err := ms.db.GetBookFiles(primaryID)
	if err != nil {
		return nil, fmt.Errorf("load files of %s: %w", primaryID, err)
	}
	for _, f := range ownFiles {
		journal.SurvivorOwnFiles = append(journal.SurvivorOwnFiles, CombineFileMove{
			FileID: f.ID, FromBookID: primaryID, FilePath: f.FilePath,
			DiscBefore: f.DiscNumber, TrackBefore: f.TrackNumber,
		})
	}
	movedFiles := make(map[string][]string, len(bookIDs))
	bulk := make([]database.BookFileMove, 0, len(bookIDs))
	for _, id := range bookIDs {
		if id == primaryID {
			continue
		}
		b := books[id]
		files, err := ms.db.GetBookFiles(id)
		if err != nil {
			return nil, fmt.Errorf("load files of %s: %w", id, err)
		}
		if err := refuseUnrecordedAbsorbed(ms.db, books[primaryID], b, files); err != nil {
			return nil, err
		}
		a := CombineAbsorbed{
			BookID:           id,
			FilePath:         b.FilePath,
			IsPrimaryVersion: b.IsPrimaryVersion,
			VersionGroupID:   b.VersionGroupID,
			// SyncRedirected is set with the before-snapshot, just ahead of
			// the follow: a combine stopped before it never redirected.
		}
		if len(files) > 0 {
			ids := make([]string, len(files))
			for i := range files {
				ids[i] = files[i].ID
				a.Files = append(a.Files, CombineFileMove{
					FileID: files[i].ID, FromBookID: id, FilePath: files[i].FilePath,
					DiscBefore: files[i].DiscNumber, TrackBefore: files[i].TrackNumber,
				})
			}
			movedFiles[id] = ids
			bulk = append(bulk, database.BookFileMove{FileIDs: ids, SourceBookID: id})
		}
		if eidStore != nil {
			mappings, err := ms.db.GetExternalIDsForBook(id)
			if err != nil {
				return nil, fmt.Errorf("load external ids of %s: %w", id, err)
			}
			for _, m := range mappings {
				// Tombstoned mappings are dead reimport blockers; they ride along
				// with ReassignExternalIDs but resolve to no book, so they are
				// neither checked nor moved back by undo.
				if !m.Tombstoned {
					a.ExternalIDs = append(a.ExternalIDs, CombineExternalID{Source: m.Source, ExternalID: m.ExternalID})
				}
			}
		}
		journal.Absorbed = append(journal.Absorbed, a)
	}

	// Everything that can refuse for want of an answer is settled BEFORE the
	// journal exists, so a refusal leaves nothing Pending (the journal lists every
	// absorbed book and the failure would be wrapped as a CombineIncompleteError
	// telling the user to revert a combine that never wrote anything). The
	// survivor's own file is planned here (it is attached after the pointer is
	// journaled; nothing runs between the two to change the answer). Each absorbed
	// book that has no rows and so attaches its FilePath has its path resolved now
	// (the lookups and the pick, so an unanswerable lookup or an unreadable holder
	// refuses here); its plan is made later, after the bulk move and the
	// survivor's own attach, because those change which rows hold the path (an
	// absorbed path equal to the survivor's must find the survivor's row, not plan
	// a second one).
	//
	// arriving is the set of paths of the rows the bulk move below brings onto the
	// survivor, taken from the rows this combine already holds (the journal's
	// Absorbed[].Files) and not from any lookup, so it is exact by row and holds
	// while memdb is warming up. A path in it is not planned: the bulk move
	// carries the row. A rowless survivor whose FilePath is the path of a row an
	// absorbed book owns used to move that row in its own attach, ahead of the
	// bulk move, which then could not find it under its source and stopped the
	// combine after its journal, every time.
	arriving := make(map[string]bool)
	for _, a := range journal.Absorbed {
		for _, fm := range a.Files {
			arriving[fm.FilePath] = true
		}
	}
	ownPlan, err := ms.planOwnFile(survivor, arriving)
	if err != nil {
		return nil, fmt.Errorf("combine refused: %w", err)
	}
	for _, a := range journal.Absorbed {
		if len(movedFiles[a.BookID]) == 0 && a.FilePath != "" && !arriving[a.FilePath] {
			if err := refuseFolderAsFile(a.BookID, a.FilePath); err != nil {
				return nil, fmt.Errorf("combine refused: absorbed book %s: %w", a.BookID, err)
			}
			if _, err := ms.resolvePathHolder(a.FilePath, survivor.ID); err != nil {
				return nil, fmt.Errorf("combine refused: absorbed book %s: %w", a.BookID, err)
			}
		}
	}

	if err := ms.putCombineJournal(journal); err != nil {
		return nil, fmt.Errorf("combine refused: undo journal could not be written: %w", err)
	}
	opID := UndoOperationID(opts.OperationID)
	if _, err := ms.recordJournalPointer(opID, primaryID, CombineJournalPointerType, journal.ID); err != nil {
		// Nothing was mutated. The journal must not stay Pending listing the
		// absorbed books: rewritten empty, it records the refusal and undoes
		// to nothing (the rule dedup.MergeSplitBookClusterWithOptions keeps).
		journal.Absorbed, journal.SurvivorOwnFiles = nil, nil
		journal.Status = CombineJournalApplied
		journal.Warnings = append(journal.Warnings, fmt.Sprintf("refused before its first write: %v", err))
		if werr := ms.putCombineJournal(journal); werr != nil {
			mlog.Error("combine refused but its pending journal was not emptied journal=%s survivor=%s err=%s",
				journal.ID, logger.SanitizeLogValue(primaryID), logger.SanitizeLogValue(fmt.Sprint(werr)))
		}
		return nil, fmt.Errorf("combine refused: undo pointer could not be journaled: %w", err)
	}
	res.OperationID = opID
	incomplete = &CombineIncompleteError{JournalID: journal.ID, OperationID: opID}

	// persist re-writes the journal. Every call precedes a mutation (or
	// records one that just ran before the next can start), so a failure
	// stops the combine: going on would write a step the journal on disk does
	// not name. The journal is left Pending and names everything done so far,
	// so reverting the operation replays exactly that.
	persist := func(step string) error {
		if err := ms.putCombineJournal(journal); err != nil {
			mlog.Error("combine: undo journal not updated at %s; combine stopped journal=%s err=%s",
				step, journal.ID, logger.SanitizeLogValue(fmt.Sprint(err)))
			return fmt.Errorf("combine stopped: undo journal %s not updated at %s (left %s): %w", journal.ID, step, CombineJournalPending, err)
		}
		return nil
	}

	// Materialize the survivor's own single-file (virtual-segment) audio as a
	// BookFile so the combined book owns ALL its files explicitly.
	ownN, ownWarnings, err := ms.attachJournaledFile(journal, &journal.SurvivorFiles, ownPlan, survivor.ID)
	if err != nil {
		return nil, fmt.Errorf("combine refused: %w", err)
	}
	res.FilesMoved += ownN
	res.Warnings = append(res.Warnings, ownWarnings...)

	// Move every absorbed book's files onto the survivor in ONE batch, before the
	// per-book loop below.
	//
	// MoveBookFilesToBook recomputes both of its books, so moving inside the loop
	// recomputed the survivor once per absorbed book — each one re-reading the
	// survivor's entire, steadily growing file set. Batching pays a single
	// recompute per distinct book for the whole combine.
	//
	// The batch is atomic, so a failure here writes nothing and returns. No
	// per-book fallback, deliberately — a partially-moved combine is exactly what
	// the early return exists to prevent. The journal already lists every move
	// (planned above), so no write is needed before it.
	if len(bulk) > 0 {
		if err := ms.db.MoveBookFilesToBookBulk(bulk, survivor.ID); err != nil {
			if errors.Is(err, database.ErrBookFileConflict) {
				// The store gave up because the rows kept changing under the
				// batch; it is atomic, so nothing moved. This is busy, not
				// broken: settle the journal and answer as a refusal the caller
				// can retry, not as a combine stopped part-way.
				return nil, ms.settleBusyCombine(journal, &incomplete, survivor.ID, err)
			}
			if !errors.Is(err, database.ErrBookFileDurabilityUnknown) {
				return nil, fmt.Errorf("move files -> %s: %w", survivor.ID, err)
			}
			// Applied and visible; only the fsync failed. The files HAVE
			// moved, so the combine must finish: returning here left the
			// absorbed books live with zero files. Recorded on the journal.
			mlog.Error("combine: move of files -> %s was written but its fsync failed (%s); durability unknown, treating it as applied",
				logger.SanitizeLogValue(survivor.ID), logger.SanitizeLogValue(fmt.Sprint(err)))
			journal.Warnings = append(journal.Warnings, fmt.Sprintf("move of files -> %s: durability unknown (%v); treated as applied", survivor.ID, err))
		}
	}

	// Each entry is updated IN the journal (by index), so every persist
	// writes what has run so far.
	absorbedOrder := make([]string, 0, len(journal.Absorbed))
	for _, a := range journal.Absorbed {
		absorbedOrder = append(absorbedOrder, a.BookID)
	}
	entryOf := func(id string) *CombineAbsorbed {
		for i := range journal.Absorbed {
			if journal.Absorbed[i].BookID == id {
				return &journal.Absorbed[i]
			}
		}
		return nil
	}
	// stopErr is the context's error once it ended mid-loop. From then on only
	// the books whose files the bulk move took are still processed: those
	// have no files of their own until they are retired, so stopping before
	// one would leave it live and empty. A book with nothing moved has not
	// been touched, and stopping before it is safe.
	var stopErr error
	untouched := 0
	for _, id := range absorbedOrder {
		if stopErr == nil && opts.Context != nil {
			if err := opts.Context.Err(); err != nil {
				stopErr = err
				mlog.Warn("combine: context ended before %s; finishing the books whose files already moved and leaving the rest untouched journal=%s err=%s",
					logger.SanitizeLogValue(id), journal.ID, logger.SanitizeLogValue(fmt.Sprint(err)))
			}
		}
		if stopErr != nil && len(movedFiles[id]) == 0 {
			// Dropped in memory only. Nothing was written for this book, so
			// the journal on disk is not wrong for naming it (the undo
			// tolerates an entry that never ran), and the next persist, which
			// a moved book's retirement makes, and the final one write the
			// reduced list. A persist here could fail on a store error and
			// return before the moved books later in the order are retired,
			// which is the state this stop handling exists to prevent.
			journal.Absorbed = slices.DeleteFunc(journal.Absorbed, func(e CombineAbsorbed) bool { return e.BookID == id })
			untouched++
			continue
		}
		a := entryOf(id)

		// A book deleted by something else between validation and here is
		// skipped, not fatal. If the bulk move already took its files, its
		// entry stays so the journal still names those moves; undo then
		// refuses, because a vanished book cannot be restored. With nothing
		// moved its entry is dropped now, so a later stop cannot leave a
		// journal that refuses over a book the combine never touched.
		if cur, _ := ms.db.GetBookByID(id); cur == nil {
			mlog.Warn("combine: absorbed book vanished mid-combine; skipped id=%s journal=%s", logger.SanitizeLogValue(id), logger.SanitizeLogValue(journal.ID))
			if len(movedFiles[id]) > 0 {
				journal.Warnings = append(journal.Warnings, fmt.Sprintf("absorbed book %s vanished after its files moved", id))
			} else {
				journal.Absorbed = slices.DeleteFunc(journal.Absorbed, func(e CombineAbsorbed) bool { return e.BookID == id })
				if err := persist("dropping vanished book " + id); err != nil {
					return nil, err
				}
			}
			continue
		}

		// Attach this book's files to the survivor. The move itself happened in
		// the batched pre-pass above; movedFiles carries the ids it took.
		if ids := movedFiles[id]; len(ids) > 0 {
			// Carry each moved file's sync_file identity (ino) onto the
			// survivor, still inside mergeSerializeMu.
			FollowFileMove(ms.db, id, survivor.ID, ids)
			res.FilesMoved += len(ids)
		} else if a.FilePath != "" {
			plan, err := ms.planVirtualFileAfterJournal(books[id], survivor.ID, arriving)
			if err != nil {
				return nil, fmt.Errorf("combine %s (journal %s left %s): %w", id, journal.ID, CombineJournalPending, err)
			}
			n, warnings, err := ms.attachJournaledFile(journal, &a.Files, plan, survivor.ID)
			if err != nil {
				return nil, fmt.Errorf("combine %s (journal %s left %s): %w", id, journal.ID, CombineJournalPending, err)
			}
			res.FilesMoved += n
			// A warning here means the absorbed book is retired below with its
			// FilePath cleared and no row under the survivor for that file (a
			// path other books hold keeps their rows; a failed write leaves
			// nothing). It goes into CombineResult.Warnings as well as the
			// journal: the HTTP combine shows it as a toast, and the regroup
			// apply (ApplyMultidisc, ApplyDuplicateOf) puts it in the review
			// item's note.
			res.Warnings = append(res.Warnings, warnings...)
		}

		// Reassign external IDs to the survivor.
		if eidStore != nil {
			if err := eidStore.ReassignExternalIDs(id, survivor.ID); err != nil {
				slog.Warn("combine ReassignExternalIDs", "from", id, "to", survivor.ID, "err", err)
				// Nothing moved, so undo has nothing to move back.
				a.ExternalIDs = nil
				journal.Warnings = append(journal.Warnings, fmt.Sprintf("external ids of %s were not reassigned: %v", id, err))
			}
		}

		// Carry the absorbed shell's sync identity and listening position onto
		// the survivor, snapshotting both sides first so undo can put them
		// back (mergeUserProgress DRAINS the loser; nothing else keeps it).
		// The before-snapshot is journaled BEFORE the follow drains anything,
		// as FollowAbsorbedJournaled does for the split merge: a stop inside
		// the follow still leaves undo what it needs.
		//
		// Per user: a user whose progress cannot be read (a corrupt row) is
		// skipped, logged and reported in the journal warnings, and their
		// rows stay where they are. Only users in the before-snapshot are
		// followed, so no progress moves without its undo journal. With no
		// sync layer (a nil syncFollower) the progress is still journaled
		// and followed; only the redirect is not recorded.
		//
		// A pending repair naming either book is completed first (its follows
		// take their own stripes), then every user's stripes on both books are
		// held from the before-snapshot through the after-snapshot
		// (followStripes says why), so the journal describes exactly what the
		// follow moved. persist writes only the combine journal. Lock order:
		// mergeSerializeMu (held), then these stripes.
		completePendingInvolving(ms.db, []string{survivor.ID, id})
		if err := func() error {
			defer database.LockUserBookStates(followStripes(users, id, survivor.ID)...)()
			before, followable, skipped := snapshotPair(ms.db, users, id, survivor.ID)
			ms.reportSkippedProgress(journal, id, "not journaled or followed; a pending-repair record holds their move", skipped)
			a.Progress = buildProgressJournal(before, progressSnap{})
			a.SyncRedirected = ms.syncFollower != nil
			if err := persist("following the progress of " + id); err != nil {
				return err
			}
			if err := followUsersLocked(ms.db, ms.syncFollower, survivor.ID, id, followable, nil, len(skipped) > 0); err != nil {
				// Not retired: the absorbed book keeps its state and stays live.
				return fmt.Errorf("carry user state of %s (journal %s left %s): %w", id, journal.ID, CombineJournalPending, err)
			}
			after, _, afterSkipped := snapshotPair(ms.db, followable, id, survivor.ID)
			ms.reportSkippedProgress(journal, id, "followed, but the after-snapshot failed; undo leaves their survivor progress as is", afterSkipped)
			a.Progress = buildProgressJournal(before, after)
			return nil
		}(); err != nil {
			return nil, err
		}
		// The after-snapshot is what lets an undo tell the follow's write
		// from listening done on the survivor since: journal it now, not only
		// with the next step.
		if err := persist("recording the progress follow of " + id); err != nil {
			return nil, err
		}

		// Guard (mirrors applyFSRegroup): never retire a book that still owns
		// files — that would orphan audio. After the move it must be empty.
		if remaining, _ := ms.db.GetBookFiles(id); len(remaining) != 0 {
			return nil, fmt.Errorf("book %s still owns %d files after move; aborting soft-delete (journal %s left %s)",
				id, len(remaining), journal.ID, CombineJournalPending)
		}
		// The soft-delete stamp is minted and journaled BEFORE the write, and
		// the write sets exactly it. Undo restores only a row carrying the
		// journal's stamp (retiredByJournal), so a stamp journaled after the
		// write would leave a crash in between with a retired book no undo
		// could ever restore. A journal that names the stamp of a write that
		// never landed is harmless: the row is still live and the undo leaves
		// it alone.
		stamp := time.Now().UTC()
		a.MarkedForDeletionAt = &stamp
		if err := persist("retiring " + id); err != nil {
			a.MarkedForDeletionAt = nil
			return nil, err
		}
		stored, err := ms.softDeleteAbsorbed(id, stamp)
		if err != nil {
			return nil, fmt.Errorf("soft-delete absorbed book %s (journal %s left %s): %w", id, journal.ID, CombineJournalPending, err)
		}
		res.BooksDeleted++
		if !stored.Equal(stamp) {
			// The store kept a different value (it rounds, or another writer
			// stamped the row): journal what it holds.
			a.MarkedForDeletionAt = stored
			if err := persist("recording the stored retirement stamp of " + id); err != nil {
				return nil, err
			}
		}
	}
	// Only books the combine retired (or whose files it moved) stay in the
	// final journal.
	kept := make([]CombineAbsorbed, 0, len(journal.Absorbed))
	for _, a := range journal.Absorbed {
		if a.MarkedForDeletionAt != nil || len(movedFiles[a.BookID]) > 0 {
			kept = append(kept, a)
		}
	}
	journal.Absorbed = kept
	if stopErr == nil {
		// The body is complete: from here a caller may renumber the survivor's
		// rows (regroup_apply stamps play order once this returns nil), so the
		// undo must restore their numbers. Journaled before returning, or the
		// combine stops: a renumbering the journal does not allow for would
		// survive the undo.
		journal.SurvivorNumbering = SurvivorNumberingMayChange
		if err := persist("the end of the combine body (every file is moved and every absorbed book retired; the aggregate recompute, version-group hand-off and override did not run)"); err != nil {
			return nil, err
		}
	} else if err := persist("the end of a combine its context stopped (every book whose files moved is retired; the aggregate recompute and version-group hand-off did not run)"); err != nil {
		return nil, err
	}

	if err := ms.db.RecomputeBookAggregates(survivor.ID); err != nil {
		slog.Warn("combine RecomputeBookAggregates", "id", survivor.ID, "err", err)
	}

	// An absorbed shell that was its version group's primary is soft-deleted
	// above, which left that group with no live primary: hand each group an
	// absorbed book belonged to on with versionprimary, after the file moves
	// and aggregates (the survivor may itself be in one of those groups, and
	// is ranked on the files it now owns). UndoCombine restores such a shell
	// as non-primary when another member holds the flag by then.
	//
	// The survivor's own group goes through the same rule even when no
	// absorbed book was in it: the survivor may just have become the only
	// whole copy there, next to a main version that has lost its audio. A
	// group with a healthy main version keeps it.
	leftGroups := map[string]bool{}
	if gid := survivor.VersionGroupID; gid != nil && *gid != "" {
		leftGroups[*gid] = true
	}
	for _, a := range kept {
		if a.VersionGroupID != nil && *a.VersionGroupID != "" {
			leftGroups[*a.VersionGroupID] = true
		}
	}
	handOffLeftGroups(ms.db, leftGroups)

	if stopErr != nil {
		// Every absorbed book is complete or untouched, the survivor's
		// aggregates and the groups' primaries are settled; the override and
		// the Applied status are not written. No renumbering can have run
		// (SurvivorNumbering is still Untouched), so a revert has nothing to
		// restore there.
		return nil, fmt.Errorf("combine stopped: %w (%d absorbed book(s) retired, %d left untouched; journal %s left %s, reverting the operation puts back what ran)",
			stopErr, res.BooksDeleted, untouched, journal.ID, CombineJournalPending)
	}

	// The override is planned (every before-value read, the author looked
	// up), journaled, and only then written, a new author row included
	// (writeCombineOverride creates it and journals its id before linking
	// it); an override the journal could not record is not written at all,
	// and leaves no author row behind. Written unjournaled, a
	// failure of the final journal write would leave it with no undo.
	if override != nil && (override.Title != "" || override.Author != "" || override.Narrator != "") {
		if plan := ms.planCombineOverride(primaryID, override); plan != nil {
			journal.Override = plan
			if err := ms.putCombineJournal(journal); err != nil {
				journal.Override = nil
				msg := fmt.Sprintf("metadata override not applied: its undo could not be journaled: %v", err)
				mlog.Error("combine: %s journal=%s survivor=%s", logger.SanitizeLogValue(msg), journal.ID, logger.SanitizeLogValue(survivor.ID))
				journal.Warnings = append(journal.Warnings, msg)
				res.Warnings = append(res.Warnings, msg)
			} else {
				warns := ms.writeCombineOverride(primaryID, plan, func() error { return ms.putCombineJournal(journal) })
				journal.Warnings = append(journal.Warnings, warns...)
				res.Warnings = append(res.Warnings, warns...)
				// Records the before-values the writes actually replaced and
				// drops any sub-write that failed. A failure here is carried by
				// the final write below.
				if err := ms.putCombineJournal(journal); err != nil {
					mlog.Warn("combine: override written; its journal update waits for the final write journal=%s err=%s",
						journal.ID, logger.SanitizeLogValue(fmt.Sprint(err)))
				}
			}
		}
	}

	// The survivor takes the narrowest visibility of the combined books
	// (visibility.go). Not journaled for undo on purpose: it only narrows, and
	// an undo that left the survivor hidden shows less, never more.
	combined := make([]*database.Book, 0, len(books))
	for _, id := range bookIDs {
		combined = append(combined, books[id])
	}
	if vis := strictestVisibility(combined); vis.restricted {
		if _, err := ms.db.ModifyBook(survivor.ID, func(b *database.Book) error {
			vis.tighten(b)
			return nil
		}); err != nil {
			mlog.Error("combine: survivor %s did not take the combined books' visibility (hidden/explicit/shares): %s",
				logger.SanitizeLogValue(survivor.ID), logger.SanitizeLogValue(fmt.Sprint(err)))
			res.Warnings = append(res.Warnings, fmt.Sprintf("the combined books' visibility could not be written to the survivor: %v", err))
		}
	}

	ms.reportCombineListing(survivor.ID, journal, res)

	journal.Status = CombineJournalApplied
	res.JournalID = journal.ID
	if err := ms.putCombineJournal(journal); err != nil {
		// The combine is done and cannot be failed now. Its journal stays
		// Pending, but it names every step that ran (each was journaled
		// before or as it ran, the override included), so reverting the
		// operation replays it exactly, as for a combine stopped part way.
		mlog.Error("combine applied but its journal could not be marked applied; it stays pending and reverting operation %s replays it journal=%s survivor=%s err=%s",
			logger.SanitizeLogValue(opID), journal.ID, logger.SanitizeLogValue(survivor.ID), logger.SanitizeLogValue(fmt.Sprint(err)))
		res.JournalPending = err.Error()
	}

	mlog.Info("combined books into one survivor=%s journal=%s files_moved=%d books_soft_deleted=%d",
		logger.SanitizeLogValue(survivor.ID), journal.ID, res.FilesMoved, res.BooksDeleted)
	return res, nil
}

// softDeleteAbsorbed soft-deletes a combine's absorbed shell with exactly the
// stamp the caller journaled and CLEARS its FilePath, returning the
// MarkedForDeletionAt stamp as the store kept it (read back).
//
// Clearing FilePath is what makes the soft delete safe: the path now belongs to
// a file row the survivor owns, and a purge with delete_files (audiobooks.RunPurge, nightly
// or manual) os.Remove()s a purged single-file book's FilePath. The journal keeps the
// original for undo. A separate function from SoftDeleteBook because
// MergeBooks' losers keep their own files and must keep their FilePath.
func (ms *Service) softDeleteAbsorbed(bookID string, stamp time.Time) (*time.Time, error) {
	// ModifyBook: the three columns are set on the row as it is under the
	// write lock, so a column another writer committed in the meantime is
	// not reverted by a whole-row write of a stale read.
	written, err := ms.db.ModifyBook(bookID, func(b *database.Book) error {
		t := true
		at := stamp
		b.MarkedForDeletion = &t
		b.MarkedForDeletionAt = &at
		b.FilePath = ""
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("soft-delete absorbed %s: %w", bookID, err)
	}
	if written == nil {
		return nil, &BookNotFoundError{BookID: bookID}
	}
	stored, err := ms.db.GetBookByID(bookID)
	if err != nil || stored == nil || stored.MarkedForDeletionAt == nil {
		return nil, fmt.Errorf("read back soft-delete of %s: %v", bookID, err)
	}
	return stored.MarkedForDeletionAt, nil
}

// progressSnap is one moment's progress on both sides of a FollowMerge.
type progressSnap struct {
	absState, survState map[string]*database.UserBookState
	absPos, survPos     map[string][]database.UserPosition
}

func (ms *Service) reportSkippedProgress(j *CombineJournal, absorbedID, what string, skipped map[string]error) {
	ids := make([]string, 0, len(skipped))
	for u := range skipped {
		ids = append(ids, u)
	}
	slices.Sort(ids)
	for _, u := range ids {
		mlog.Warn("combine: progress of user=%s on absorbed=%s %s: %s",
			logger.SanitizeLogValue(u), logger.SanitizeLogValue(absorbedID), what, logger.SanitizeLogValue(fmt.Sprint(skipped[u])))
		j.Warnings = append(j.Warnings, fmt.Sprintf("progress of user %s on %s %s: %v", u, absorbedID, what, skipped[u]))
	}
}

// buildProgressJournal keeps only users who had progress on the absorbed book
// before the follow — nobody else's progress was touched by FollowMerge.
func buildProgressJournal(before, after progressSnap) []CombineUserProgress {
	var out []CombineUserProgress
	userIDs := map[string]bool{}
	for u := range before.absState {
		userIDs[u] = true
	}
	for u := range before.absPos {
		userIDs[u] = true
	}
	ids := make([]string, 0, len(userIDs))
	for u := range userIDs {
		ids = append(ids, u)
	}
	slices.Sort(ids)
	for _, u := range ids {
		p := CombineUserProgress{
			UserID:              u,
			AbsorbedState:       before.absState[u],
			AbsorbedPositions:   before.absPos[u],
			SurvivorStateBefore: before.survState[u],
			SurvivorPosBefore:   before.survPos[u],
			SurvivorStateAfter:  after.survState[u],
			SurvivorPosAfter:    after.survPos[u],
		}
		// Only an entry with an after-snapshot can have a survivor
		// put-back, so only it needs the id its marker is keyed by. Each
		// follow builds that entry once (the before-only build persisted
		// ahead of the follow has no after-snapshot), so the id is minted
		// once per follow.
		if p.SurvivorStateAfter != nil || len(p.SurvivorPosAfter) > 0 {
			p.FollowID = ulid.Make().String()
		}
		out = append(out, p)
	}
	return out
}

// planCombineOverride reads everything an undo of the override needs before
// anything is written, under the merge lock: the survivor's title, narrator,
// author id and author links, and the lock rows the override will write. It
// looks the author up by name: an existing author's id is AuthorIDAfter up
// front; a new author is created by writeCombineOverride once this plan is
// journaled, and AuthorIDAfter journaled before any link is written. A field
// that cannot be planned is dropped from the plan, and a plan with nothing
// left is nil. The lock rows read here are what the journal holds until the
// write: recordOverrideLocks reads them again, under the lock, right before
// it writes.
//
// Creation gate. The override is often PREFILLED from one of the books being
// combined rather than typed, so a book already carrying an author row like
// "Track 01" would otherwise propagate that name onto the survivor. Logged at
// Warn rather than dropped quietly: a rejected author is a change the caller
// asked for that did not happen. The predicate lives in internal/personname,
// not internal/dedup: six dedup files import this package, so anything
// reachable from here has to sit in a leaf.
func (ms *Service) planCombineOverride(primaryID string, override *CombineOverride) *CombineOverrideUndo {
	plan := &CombineOverrideUndo{Applied: *override, FieldStates: map[string]*database.MetadataFieldState{}}
	b, err := ms.db.GetBookByID(primaryID)
	if err != nil || b == nil {
		mlog.Warn("combine override: survivor %s unreadable; override not applied: %v", logger.SanitizeLogValue(primaryID), err)
		return nil
	}
	plan.TitleBefore = b.Title
	plan.NarratorBefore = b.Narrator
	plan.AuthorIDBefore = b.AuthorID

	if override.Author != "" {
		cleaned, ok := personname.CleanAuthorNameForCreation(override.Author)
		if !ok {
			slog.Warn("combine override author rejected as unusable; survivor left unchanged",
				"id", logger.SanitizeLogValue(primaryID), "author", logger.SanitizeLogValue(override.Author))
			plan.Applied.Author = ""
		} else {
			// Applied.Author names the author actually linked: the lock
			// row records this cleaned name, not the raw override.
			plan.Applied.Author = cleaned
			// Looked up only: a new author row is created by
			// writeCombineOverride, after this plan is journaled. Created
			// here, every override the combine then skipped (the plan's
			// journal write failed, the lock rows were unreadable) left an
			// author row nothing links to and no undo removes.
			author, aerr := ms.db.GetAuthorByName(cleaned)
			prior, perr := ms.db.GetBookAuthors(primaryID)
			switch {
			case aerr != nil:
				slog.Warn("combine override author", "name", logger.SanitizeLogValue(override.Author), "err", logger.SanitizeLogValue(fmt.Sprint(aerr)))
				plan.Applied.Author = ""
			case perr != nil:
				// Without the links it replaces, the undo could not put
				// them back: the author is not overridden.
				mlog.Warn("combine override: prior authors of %s unreadable; author not overridden: %s", logger.SanitizeLogValue(primaryID), logger.SanitizeLogValue(fmt.Sprint(perr)))
				plan.Applied.Author = ""
			default:
				if author != nil {
					id := author.ID
					plan.AuthorIDAfter = &id
				}
				plan.AuthorsBefore = prior
			}
		}
	}

	lockKeys := []string{}
	if plan.Applied.Title != "" {
		lockKeys = append(lockKeys, database.FieldKeyTitle)
	}
	if plan.Applied.Narrator != "" {
		lockKeys = append(lockKeys, database.FieldKeyNarrator)
	}
	if plan.Applied.Author != "" {
		lockKeys = append(lockKeys, database.FieldKeyAuthorName)
	}
	if len(lockKeys) == 0 {
		return nil
	}
	states, err := ms.db.GetMetadataFieldStates(primaryID)
	if err != nil {
		// The override writes lock rows; an undo that cannot know which
		// existed before would remove or keep the wrong ones.
		mlog.Warn("combine override: lock rows of %s unreadable; override not applied: %s", logger.SanitizeLogValue(primaryID), logger.SanitizeLogValue(fmt.Sprint(err)))
		return nil
	}
	byField := map[string]database.MetadataFieldState{}
	for _, st := range states {
		byField[st.Field] = st
	}
	for _, k := range lockKeys {
		if st, ok := byField[k]; ok {
			st := st
			plan.FieldStates[k] = &st
		} else {
			plan.FieldStates[k] = nil
		}
	}
	return plan
}

// overrideAuthorRole is the role of the one book_authors link an author
// override writes: (AuthorIDAfter, overrideAuthorRole). The undo takes back
// exactly that link (overrideAuthorsToRestore); a link to the same author in
// any other role was added by someone else and is kept.
const overrideAuthorRole = "author"

// writeCombineOverride writes a journaled override plan onto the survivor.
// The before-values are refreshed from the row each write actually replaces
// (ModifyBook), and a sub-write that fails is dropped from the plan (its
// Applied field and lock-row entry cleared, AuthorIDAfter nil, AuthorCreated
// false) so the undo neither checks nor rolls back a change that never
// happened. The caller re-journals the plan afterwards.
//
// It returns the warnings the caller reports on the combine result and the
// journal: an author override it dropped, and an author row it created for
// that override that nothing credits now. That row is left in place, never
// deleted here (see createdAuthorNote for why); maintenance.purge-empty-authors
// can remove it.
func (ms *Service) writeCombineOverride(primaryID string, plan *CombineOverrideUndo, persist func() error) (warnings []string) {
	if plan.Applied.Title != "" || plan.Applied.Narrator != "" {
		// ModifyBook: only Title and Narrator are written, on the row as it
		// is under the write lock, so a column another writer committed in
		// the meantime survives.
		fresh, err := ms.db.ModifyBook(primaryID, func(b *database.Book) error {
			plan.TitleBefore = b.Title
			plan.NarratorBefore = b.Narrator
			if plan.Applied.Title != "" {
				b.Title = plan.Applied.Title
			}
			if plan.Applied.Narrator != "" {
				n := plan.Applied.Narrator
				b.Narrator = &n
			}
			return nil
		})
		if err != nil || fresh == nil {
			slog.Warn("combine override ModifyBook", "id", primaryID, "err", err)
			if err == nil {
				err = errors.New("book not found")
			}
			warnings = append(warnings, fmt.Sprintf("title/narrator override not applied: the book could not be written: %v", err))
			plan.Applied.Title, plan.Applied.Narrator = "", ""
			delete(plan.FieldStates, database.FieldKeyTitle)
			delete(plan.FieldStates, database.FieldKeyNarrator)
		} else {
			slog.Info("combine applied metadata override", "id", fresh.ID,
				"title", plan.Applied.Title, "narrator", plan.Applied.Narrator)
			// The override is the user's explicit choice for the survivor.
			// Record it as a lock, or the next metadata fetch is free to
			// replace the value they just picked.
			userSet := map[string]any{}
			if plan.Applied.Title != "" {
				userSet[database.FieldKeyTitle] = plan.Applied.Title
			}
			if plan.Applied.Narrator != "" {
				userSet[database.FieldKeyNarrator] = plan.Applied.Narrator
			}
			if err := ms.recordOverrideLocks(fresh.ID, plan, userSet, database.FieldKeyTitle, database.FieldKeyNarrator); err != nil {
				slog.Warn("combine override lock rows", "id", fresh.ID, "err", err)
			}
		}
	}
	if plan.Applied.Author == "" {
		return warnings
	}
	// dropAuthor takes the author out of the plan and says why on the
	// result. An author row this combine created for it is left in place
	// (createdAuthorNote): the plan that names it is about to be rewritten
	// without it, so the warning is the only record that it came from here.
	dropAuthor := func(why string) {
		warnings = append(warnings, fmt.Sprintf("author override %q not applied: %s", plan.Applied.Author, why))
		if plan.AuthorCreated && plan.AuthorIDAfter != nil {
			warnings = append(warnings, ms.createdAuthorNote(*plan.AuthorIDAfter, plan.Applied.Author)...)
		}
		plan.Applied.Author = ""
		plan.AuthorIDAfter = nil
		plan.AuthorCreated = false
		delete(plan.FieldStates, database.FieldKeyAuthorName)
	}
	if plan.AuthorIDAfter == nil {
		// A new author: created only now that the plan is journaled, and its
		// id journaled, with the fact that this combine created it, before
		// any link names it, so the undo always knows which links to put back
		// and whether this combine created the row. A journal on disk that
		// names the author but no id (a crash in between) has no link to
		// undo. If that journal write fails the override is dropped and the
		// row is left, with a warning (dropAuthor): an author no book credits
		// is maintenance.purge-empty-authors' to remove.
		//
		// MintAuthor, not GetAuthorByName then CreateAuthor: it reports
		// whether THIS call wrote the row, and only a row it wrote is
		// journaled as created. An author another writer created in the gap
		// is linked like any existing one, and no warning names it.
		author, minted, err := ms.db.MintAuthor(plan.Applied.Author)
		if err != nil || author == nil {
			mlog.Warn("combine override: author %s not created; author not overridden: %s",
				logger.SanitizeLogValue(plan.Applied.Author), logger.SanitizeLogValue(fmt.Sprint(err)))
			dropAuthor(fmt.Sprintf("the author could not be created: %v", err))
			return warnings
		}
		id := author.ID
		plan.AuthorIDAfter = &id
		plan.AuthorCreated = minted
		if err := persist(); err != nil {
			mlog.Error("combine override: author %d (%s) could not be journaled; author not overridden: %s",
				id, logger.SanitizeLogValue(plan.Applied.Author), logger.SanitizeLogValue(fmt.Sprint(err)))
			dropAuthor(fmt.Sprintf("its undo could not be journaled: %v", err))
			return warnings
		}
	}
	authorID := *plan.AuthorIDAfter
	if err := ms.db.SetBookAuthors(primaryID, []database.BookAuthor{
		{BookID: primaryID, AuthorID: authorID, Role: overrideAuthorRole, Position: 0},
	}); err != nil {
		slog.Warn("combine override SetBookAuthors", "id", logger.SanitizeLogValue(primaryID), "author", logger.SanitizeLogValue(plan.Applied.Author), "err", logger.SanitizeLogValue(fmt.Sprint(err)))
		dropAuthor(fmt.Sprintf("the author link could not be written: %v", err))
		return warnings
	}
	// Also set the author on the book row. ModifyBook: only AuthorID and the
	// Author object are written, and their before-values come from that row.
	// Both, because most readers show the stored object's name and look the
	// id up only when there is none: a combine that set the id alone left the
	// book under the name of the author it had before.
	linked := database.Author{ID: authorID, Name: plan.Applied.Author}
	if a, aerr := ms.db.GetAuthorByName(plan.Applied.Author); aerr == nil && a != nil && a.ID == authorID {
		linked.Name = a.Name // an existing author may be spelled in another case
	}
	b, err := ms.db.ModifyBook(primaryID, func(b *database.Book) error {
		plan.AuthorIDBefore, plan.AuthorBefore = b.AuthorID, b.Author
		b.AuthorID = &authorID
		b.Author = &linked
		return nil
	})
	if err != nil || b == nil {
		slog.Warn("combine override author ModifyBook", "id", primaryID, "err", err)
		// The links are written but the row is not: put the links back, so
		// the half-applied author leaves nothing for the undo to miss.
		why := fmt.Sprintf("the book's author could not be written: %v", err)
		if rerr := ms.db.SetBookAuthors(primaryID, plan.AuthorsBefore); rerr != nil {
			mlog.Error("combine override: author links of %s not put back after a failed author write: %s",
				logger.SanitizeLogValue(primaryID), logger.SanitizeLogValue(fmt.Sprint(rerr)))
			why += fmt.Sprintf("; the author links it had already written could not be put back either (%v), so book %s may still credit the new author", rerr, primaryID)
		}
		dropAuthor(why)
		return warnings
	}
	if err := ms.recordOverrideLocks(b.ID, plan, map[string]any{
		database.FieldKeyAuthorName: plan.Applied.Author,
	}, database.FieldKeyAuthorName); err != nil {
		slog.Warn("combine override author lock row", "id", b.ID, "err", err)
	}
	return warnings
}

// recordOverrideLocks writes the override's lock rows for values
// (database.RecordUserOverridesLocked), all under one hold of the book's
// metadata-state lock (database.LockMetadataState), the lock every lock-row
// writer takes: it first records in plan.FieldStates the lock rows that
// write replaces (noteOverrideLocksBefore), then writes, then records in
// plan.FieldStatesAfter what the write left (noteOverrideLocksAfter). The
// read-back used to follow the write after the lock was released, so a lock
// another writer set in between was journaled as the combine's, and the
// undo would have removed it. The before-snapshot was taken only at plan
// time (planCombineOverride), well ahead of the write and without the lock,
// so a lock someone set in between was replaced by the override and the
// undo put back the older one, or removed the lock (round 6 of the #4064
// review).
func (ms *Service) recordOverrideLocks(bookID string, plan *CombineOverrideUndo, values map[string]any, fields ...string) error {
	defer database.LockMetadataState(bookID)()
	ms.noteOverrideLocksBefore(bookID, plan, fields...)
	if err := database.RecordUserOverridesLocked(ms.db, bookID, values); err != nil {
		return err
	}
	ms.noteOverrideLocksAfter(bookID, plan, fields...)
	return nil
}

// noteOverrideLocksBefore refreshes plan.FieldStates for fields (those the
// override set: a key already in the plan) from the lock rows as they are
// right before the override's lock write; nil when there is none. The
// plan-time values (planCombineOverride) are what the journal holds if the
// process dies before the caller re-journals the plan. A failed read keeps
// them, logged. Called with the book's metadata-state lock held
// (recordOverrideLocks).
func (ms *Service) noteOverrideLocksBefore(bookID string, plan *CombineOverrideUndo, fields ...string) {
	states, err := ms.db.GetMetadataFieldStates(bookID)
	if err != nil {
		mlog.Warn("combine override: lock rows of %s not read again before the lock write; the undo restores the ones read when the override was planned: %s",
			logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(err.Error()))
		return
	}
	for _, field := range fields {
		if _, set := plan.FieldStates[field]; !set {
			continue
		}
		plan.FieldStates[field] = nil
		for i := range states {
			if states[i].Field == field {
				st := states[i]
				plan.FieldStates[field] = &st
			}
		}
	}
}

// noteOverrideLocksAfter records in plan.FieldStatesAfter the lock rows the
// override's lock write just left for fields (those the override set), read
// back from the store; the caller re-journals the plan. The undo restores a
// lock row only while it still holds this (restoreOverrideLocks). A failed
// read records nothing: the undo then compares with what the lock write
// writes, which is the same lock. Called with the book's metadata-state lock
// held (recordOverrideLocks).
func (ms *Service) noteOverrideLocksAfter(bookID string, plan *CombineOverrideUndo, fields ...string) {
	states, err := ms.db.GetMetadataFieldStates(bookID)
	if err != nil {
		mlog.Warn("combine override: lock rows of %s not read back after the lock write; the undo compares with the value written: %s",
			logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(err.Error()))
		return
	}
	for _, field := range fields {
		if _, set := plan.FieldStates[field]; !set {
			continue
		}
		for i := range states {
			if states[i].Field == field {
				st := states[i]
				if plan.FieldStatesAfter == nil {
					plan.FieldStatesAfter = map[string]*database.MetadataFieldState{}
				}
				plan.FieldStatesAfter[field] = &st
			}
		}
	}
}

// virtualFilePlan is what attaching a virtual single-file book's FilePath to
// a target book takes (planVirtualFile): nothing, a move of the row already at
// that path, or a new row. Planned before any write, so the combine can
// journal the row (its id included) before it exists or moves.
type virtualFilePlan struct {
	// fm is the journal record; FileID is empty when nothing is written.
	fm CombineFileMove
	// existing is the row to move (nil for a new row).
	existing *database.BookFile
	// create is the row to create (nil for a move).
	create *database.BookFile
	// attached is true when the target ends up owning a row for the path
	// (already, or once applied).
	attached bool
	// warning is set when the plan is empty on purpose and the combine goes on
	// without a row for the file: attachJournaledFile records it on the journal,
	// and the combine puts it in its result.
	warning string
	// notice is set when the plan moves a row that deserves a line in the journal
	// (a trashed book's row): attachJournaledFile records it there only.
	notice string
}

// planOwnFile plans materializing a single-file book's FilePath as a BookFile
// when it has no BookFile rows yet (the virtual-segment model). An error means
// the path could not be checked and nothing may be planned from it. arriving is
// planVirtualFile's: the paths of the rows the same combine moves onto b.
func (ms *Service) planOwnFile(b *database.Book, arriving map[string]bool) (virtualFilePlan, error) {
	if b.FilePath == "" {
		return virtualFilePlan{}, nil
	}
	files, err := ms.db.GetBookFiles(b.ID)
	if err != nil {
		// A read error is not "no rows": planning a row for a book that already
		// has them would put a second live row on its file.
		return virtualFilePlan{}, fmt.Errorf("cannot tell whether book %s already has file rows: %w", b.ID, err)
	}
	if len(files) > 0 {
		return virtualFilePlan{}, nil // already materialized
	}
	return ms.planVirtualFile(b, b.ID, arriving)
}

// ErrFolderWithoutFileRows refuses a combine of a book that has no file rows and
// whose path is a folder.
var ErrFolderWithoutFileRows = errors.New("the book's path is a folder and it has no file records; record its files first")

// refuseFolderAsFile returns ErrFolderWithoutFileRows when path is a folder on
// disk. The virtual-segment model reads a rowless book's FilePath as its one
// audio file; for a folder book that made a file record of the folder, which
// nothing can play. A path that cannot be read is not refused: a missing file
// keeps its record, as before.
func refuseFolderAsFile(bookID, path string) error {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return nil
	}
	return fmt.Errorf("%w (book %s, %s)", ErrFolderWithoutFileRows, bookID, path)
}

// planVirtualFile plans a BookFile at book.FilePath owned by targetBookID.
// Reattach-safe per #1549: an existing row at that path is MOVED (its BookID
// can't be changed in place -- the primary key embeds it), never duplicated.
// A new row's id is minted here, so the journal can name it before it exists.
//
// arriving is the set of paths of the rows the same combine moves onto the
// target in its bulk move (nil outside a combine), known from the rows the
// combine already holds, not from a lookup. A path in it is not planned at all:
// the bulk move brings that row, and moving a row here first would leave the bulk
// move looking for it under its old owner.
//
// An error means the path could not be checked, and it is returned, never read
// as "nothing to attach": an empty plan makes attachJournaledFile report 0
// files with no error, so the combine would soft-delete the absorbed book while
// its file got no row under the survivor and the combine would still report
// success. Called before the journal exists, the error refuses the combine with
// nothing written, and that includes a row of another book that cannot be taken
// yet because the complete holder list is not available (rowTakeUnconfirmedError:
// memdb is still warming up, so the refusal is "retry later"). An empty plan
// that is chosen, not forced, carries a warning saying why (see
// resolvePathHolder), and the combine reports it.
func (ms *Service) planVirtualFile(b *database.Book, targetBookID string, arriving map[string]bool) (virtualFilePlan, error) {
	if arriving[b.FilePath] {
		return virtualFilePlan{}, nil
	}
	if err := refuseFolderAsFile(b.ID, b.FilePath); err != nil {
		return virtualFilePlan{}, err
	}
	holder, err := ms.resolvePathHolder(b.FilePath, targetBookID)
	if err != nil {
		return virtualFilePlan{}, err
	}
	if held := holder.retired; held != nil {
		mlog.Info("combine: the file is held by a retired version; no row planned for it book=%s path=%s retired_file=%s holder=%s",
			b.ID, logger.SanitizeLogValue(b.FilePath), held.ID, held.BookID)
		return virtualFilePlan{}, nil
	}
	pick := holder.pick
	if pick.warning != "" {
		mlog.Warn("combine: %s book=%s path=%s", pick.warning, b.ID, logger.SanitizeLogValue(b.FilePath))
		return virtualFilePlan{warning: fmt.Sprintf("%s (book %s, %s): not reattached", pick.warning, b.ID, b.FilePath)}, nil
	}
	if existing := pick.row; existing != nil {
		if existing.BookID == targetBookID {
			return virtualFilePlan{attached: true}, nil
		}
		p := virtualFilePlan{
			fm: CombineFileMove{
				FileID: existing.ID, FromBookID: existing.BookID, FilePath: existing.FilePath,
				DiscBefore: existing.DiscNumber, TrackBefore: existing.TrackNumber,
			},
			existing: existing,
			attached: true,
		}
		if pick.trashed {
			// Journaled, so a later restore of that book (which comes back
			// without a row for its file) can be explained.
			p.notice = fmt.Sprintf("took the row %s at %s from trashed book %s for %s", existing.ID, existing.FilePath, existing.BookID, targetBookID)
		}
		return p, nil
	}
	bf := &database.BookFile{
		ID:       ulid.Make().String(),
		BookID:   targetBookID,
		FilePath: b.FilePath,
		Format:   strings.TrimPrefix(strings.ToLower(filepath.Ext(b.FilePath)), "."),
	}
	// A virtual book is one file, so its duration is the row's; with none, a
	// header read, never a 0 for a readable file (ABS sums row durations).
	known := bookfileaudio.Known{SingleFileBook: true}
	if b.Duration != nil {
		known.BookDurationSec = *b.Duration
	}
	bookfileaudio.EnsureDuration(bf, known, nil)
	return virtualFilePlan{
		fm:       CombineFileMove{FileID: bf.ID, FromBookID: b.ID, FilePath: bf.FilePath, Created: true},
		create:   bf,
		attached: true,
	}, nil
}

// planVirtualFileAfterJournal is planVirtualFile for a plan made once the combine
// has written its journal and moved the absorbed books' rows, so the combine can
// no longer be refused. The one answer that is not final, the complete holder list
// being unavailable (rowTakeUnconfirmedError), cannot refuse there: the pre-journal
// check passed or made no strict lookup, so the list was lost while the combine
// ran (memdb lost its book_files table at runtime), or a concurrent write put a
// foreign holder on a path the pre-journal pick had found free or its own. Either
// way the plan becomes an empty one with a warning, as for a path held by several
// books. Every other error is returned.
func (ms *Service) planVirtualFileAfterJournal(b *database.Book, targetBookID string, arriving map[string]bool) (virtualFilePlan, error) {
	plan, err := ms.planVirtualFile(b, targetBookID, arriving)
	if unconfirmed, ok := errors.AsType[*rowTakeUnconfirmedError](err); ok {
		warning := fmt.Sprintf("%s (book %s, %s): not reattached", unconfirmed.reason(), b.ID, b.FilePath)
		mlog.Warn("combine: %s path=%s", warning, logger.SanitizeLogValue(b.FilePath))
		return virtualFilePlan{warning: warning}, nil
	}
	return plan, err
}

// rowTakeUnconfirmedError is resolvePathHolder's answer when the path is held by
// another book's row (named by the single-owner fallback) and the complete holder
// list that decides whether it may be taken cannot be read yet, because memdb is
// not serving. It wraps the lookup's own error, so errors.Is matches
// database.ErrOwnershipLookupIncomplete ("retry later").
type rowTakeUnconfirmedError struct {
	holderBookID string
	cause        error
}

func (e *rowTakeUnconfirmedError) reason() string {
	return fmt.Sprintf("the complete list of the rows holding the path is not available yet (memdb is not serving), so the row of book %s was not taken", e.holderBookID)
}

func (e *rowTakeUnconfirmedError) Error() string {
	return e.reason() + "; try again once the library index has finished loading (if it keeps failing, the index did not load and the server needs a restart): " + e.cause.Error()
}

func (e *rowTakeUnconfirmedError) Unwrap() error { return e.cause }

// pathHolder is what resolvePathHolder learned about a path.
type pathHolder struct {
	// retired is the retired row that holds the path, if one does (nothing may be
	// planned on it).
	retired *database.BookFile
	// pick is the row to reattach, or the reason to plan nothing.
	pick pathPick
}

// resolvePathHolder runs every lookup planVirtualFile decides from, and the
// combine runs it ahead of its journal for each absorbed book's path, so a refusal
// for want of an answer (a lookup that cannot be answered, a holder's book that
// cannot be read) happens before anything is written. An error means the path
// cannot be checked.
//
// A path held by a retired version is that version's file: the move would refuse
// the row (a retired row is only moved by the retire operations) and creating one
// would put a second row on the file, so the caller attaches nothing. The claim
// comes from the complete lookup, because the single-owner path index cannot see a
// retired row. That lookup refuses while memdb is not serving, so it is required
// only once a retired version exists (BookFileRowsAtPathForWrite): with none, no
// retired row can hold the path and the rows are the ordinary path lookup's
// (complete when memdb serves, the single-owner index's one row otherwise), which
// keeps a combine of a rowless book working through the warmup after a restart.
//
// The single-owner fallback is not enough to TAKE a row from another book, though:
// it names one row per path and cannot show a second holder, a trashed copy, or a
// keyless row. So when the pick is another book's row it is made again on the
// complete lookup (BookFileRowsAtPathStrict). While that cannot be answered the
// answer is a rowTakeUnconfirmedError, not a guess and not a combine that goes on
// without the row: the condition is transient (memdb warms up within a couple of
// minutes), so a combine that commits through it would leave a lasting result,
// a retired absorbed book whose audio is not on the survivor, that a retry a
// minute later would not have. The combine's pre-journal checks therefore refuse
// on it with nothing written (planVirtualFile and the absorbed-path check), and
// only the plan made after the journal turns it into a warning
// (planVirtualFileAfterJournal). A path held by several books, or by a book that
// is gone, is not transient and stays a warning.
func (ms *Service) resolvePathHolder(path, targetBookID string) (pathHolder, error) {
	rows, err := ms.pathRowsForWrite(path)
	if err != nil {
		return pathHolder{}, err
	}
	if held := database.RetiredClaimOnPath(rows); held != nil {
		return pathHolder{retired: held}, nil
	}
	pick, err := pickRowAtPath(rows, targetBookID, ms.db.GetBookByID)
	if err != nil {
		return pathHolder{}, fmt.Errorf("cannot tell who holds %s: %w", path, err)
	}
	if pick.row == nil || pick.row.BookID == targetBookID {
		return pathHolder{pick: pick}, nil
	}
	complete, err := database.BookFileRowsAtPathStrict(ms.db, path)
	if errors.Is(err, database.ErrOwnershipLookupIncomplete) {
		return pathHolder{}, &rowTakeUnconfirmedError{holderBookID: pick.row.BookID, cause: err}
	}
	if err != nil {
		return pathHolder{}, fmt.Errorf("cannot tell who holds %s: %w", path, err)
	}
	if held := database.RetiredClaimOnPath(complete); held != nil {
		return pathHolder{retired: held}, nil
	}
	pick, err = pickRowAtPath(complete, targetBookID, ms.db.GetBookByID)
	if err != nil {
		return pathHolder{}, fmt.Errorf("cannot tell who holds %s: %w", path, err)
	}
	return pathHolder{pick: pick}, nil
}

// pathRowsForWrite is the first lookup resolvePathHolder makes: every row at
// path, complete once a retired version exists (BookFileRowsAtPathForWrite). An
// error means the path cannot be checked.
func (ms *Service) pathRowsForWrite(path string) ([]database.BookFile, error) {
	rows, err := database.BookFileRowsAtPathForWrite(ms.db, path)
	if err != nil {
		return nil, fmt.Errorf("cannot tell whether a retired version holds %s: %w", path, err)
	}
	return rows, nil
}

// pathPick is pickRowAtPath's answer. At most one of row and warning is set; all
// zero means no live row holds the path.
type pathPick struct {
	// row is the row to reattach: the target's own (attached already) or one to
	// move onto the target.
	row *database.BookFile
	// trashed is true when row is a trashed book's.
	trashed bool
	// warning is why nothing is planned although live rows hold the path.
	warning string
}

// pickRowAtPath picks the row of rows (one path's lookup answer) that
// planVirtualFile reattaches, in this order:
//
//  1. the target's own row;
//  2. a row of a trashed (soft-deleted) book, the smallest (BookID, ID) if
//     several: a trashed copy of the file is the one nobody is using;
//  3. the row of the single other live book holding the path (#1549: moved, not
//     duplicated, and undo moves it back);
//  4. otherwise, with two or more rows of live books, or any row of a book that is
//     gone (undo could not move it back), none: taking one would leave a live
//     bystander without a file row, and which one is arbitrary. The warning says so.
//
// Retired rows are never picked (the caller has already stopped on a retired
// claim). bookOf is consulted once per book that holds a row; an error from it is
// returned, never read as "not trashed".
func pickRowAtPath(rows []database.BookFile, targetBookID string, bookOf func(id string) (*database.Book, error)) (pathPick, error) {
	var others []*database.BookFile
	for i := range rows {
		r := &rows[i]
		switch {
		case r.Retired:
		case r.BookID == targetBookID:
			return pathPick{row: r}, nil
		default:
			others = append(others, r)
		}
	}
	slices.SortFunc(others, func(x, y *database.BookFile) int {
		if c := strings.Compare(x.BookID, y.BookID); c != 0 {
			return c
		}
		return strings.Compare(x.ID, y.ID)
	})
	books := make(map[string]*database.Book, len(others))
	var trashed, live, orphans []*database.BookFile
	for _, r := range others {
		bk, seen := books[r.BookID]
		if !seen {
			var err error
			if bk, err = bookOf(r.BookID); err != nil {
				return pathPick{}, fmt.Errorf("load book %s that holds file %s: %w", r.BookID, r.ID, err)
			}
			books[r.BookID] = bk
		}
		switch {
		case bk == nil:
			orphans = append(orphans, r)
		case bk.IsSoftDeleted():
			trashed = append(trashed, r)
		default:
			live = append(live, r)
		}
	}
	switch {
	case len(trashed) > 0:
		return pathPick{row: trashed[0], trashed: true}, nil
	case len(live) == 1 && len(orphans) == 0:
		return pathPick{row: live[0]}, nil
	case len(live)+len(orphans) > 0:
		liveBooks := map[string]bool{}
		for _, r := range live {
			liveBooks[r.BookID] = true
		}
		var parts []string
		if len(live) > 0 {
			parts = append(parts, fmt.Sprintf("%d live book(s) (%d row(s))", len(liveBooks), len(live)))
		}
		if len(orphans) > 0 {
			parts = append(parts, fmt.Sprintf("%d row(s) of books that no longer exist", len(orphans)))
		}
		return pathPick{warning: "path held by " + strings.Join(parts, " and ")}, nil
	}
	return pathPick{}, nil
}

// applyVirtualFile performs a plan. It returns the number of files attached
// (0/1). A failed write returns 0 and the error; nothing was written then. A write
// that was applied but whose fsync failed (ErrBookFileDurabilityUnknown) returns 1
// AND the error: the row HAS moved or been created, so the caller must treat it as
// attached, as the bulk move in CombineBooks does.
func (ms *Service) applyVirtualFile(p virtualFilePlan, targetBookID string) (int, error) {
	switch {
	case p.existing != nil:
		oldOwnerID := p.existing.BookID
		err := ms.db.MoveBookFilesToBook([]string{p.existing.ID}, oldOwnerID, targetBookID)
		if err != nil && !errors.Is(err, database.ErrBookFileDurabilityUnknown) {
			return 0, fmt.Errorf("move row %s at %s from book %s: %w", p.existing.ID, p.existing.FilePath, oldOwnerID, err)
		}
		// Same file-move shape as the main CombineBooks loop: the row's
		// owning book id just changed, so its sync_file ino must follow.
		FollowFileMove(ms.db, oldOwnerID, targetBookID, []string{p.existing.ID})
		if err != nil {
			return 1, fmt.Errorf("move row %s at %s from book %s: %w", p.existing.ID, p.existing.FilePath, oldOwnerID, err)
		}
		return 1, nil
	case p.create != nil:
		if err := ms.db.CreateBookFile(p.create); err != nil {
			err = fmt.Errorf("create row %s at %s: %w", p.create.ID, p.create.FilePath, err)
			if errors.Is(err, database.ErrBookFileDurabilityUnknown) {
				return 1, err
			}
			return 0, err
		}
		return 1, nil
	case p.attached:
		return 1, nil
	}
	return 0, nil
}

// attachJournaledFile attaches a planned virtual file to targetBookID with the
// journal ahead of the write: the record is appended to *list and the journal
// persisted BEFORE the row is created or moved, so a crash in between leaves
// a journal that names it (undo skips a recorded row that never came to
// exist). A write that fails takes the record back out, and so the notice that
// described the move, since the row never moved. A write that was applied but
// whose fsync failed keeps the record (the row HAS moved, so undo must put it back)
// and is reported as durability unknown, treated as applied.
//
// The returned warnings are the ones the combine reports on its result: the
// plan's own (an empty plan that was chosen) and, when the write failed, a
// warning that the file has no row under targetBookID (nothing was written for
// it). Both are on the journal as well. A failed write is not an error: the
// combine goes on, as for a chosen empty plan, and says so. An error means the
// journal could not be persisted and nothing was written.
func (ms *Service) attachJournaledFile(journal *CombineJournal, list *[]CombineFileMove, p virtualFilePlan, targetBookID string) (int, []string, error) {
	var warnings []string
	if p.warning != "" {
		journal.Warnings = append(journal.Warnings, p.warning)
		warnings = append(warnings, p.warning)
	}
	if p.notice != "" {
		journal.Warnings = append(journal.Warnings, p.notice)
	}
	if p.fm.FileID == "" {
		if p.warning != "" {
			if err := ms.putCombineJournal(journal); err != nil {
				return 0, nil, fmt.Errorf("journal warning %q: %w", p.warning, err)
			}
		}
		n, err := ms.applyVirtualFile(p, targetBookID)
		if err != nil {
			if n > 0 {
				return n, append(warnings, ms.journalDurabilityUnknown(journal, p, err)), nil
			}
			// Not reachable today (an empty plan writes nothing), but a plan
			// that writes without naming a row must not fail unreported.
			warning := ms.journalFailedAttach(journal, p, targetBookID, err)
			return 0, append(warnings, warning), nil
		}
		return n, warnings, nil
	}
	*list = append(*list, p.fm)
	if err := ms.putCombineJournal(journal); err != nil {
		*list = (*list)[:len(*list)-1]
		return 0, nil, fmt.Errorf("journal file row %s before writing it: %w", p.fm.FileID, err)
	}
	n, err := ms.applyVirtualFile(p, targetBookID)
	if err != nil && n > 0 {
		// Applied; only the fsync failed. The record stays: the row moved or was
		// created, and undo needs the journal to say so.
		return n, append(warnings, ms.journalDurabilityUnknown(journal, p, err)), nil
	}
	if err != nil {
		*list = (*list)[:len(*list)-1]
		if p.notice != "" && len(journal.Warnings) > 0 && journal.Warnings[len(journal.Warnings)-1] == p.notice {
			journal.Warnings = journal.Warnings[:len(journal.Warnings)-1]
		}
		warning := ms.journalFailedAttach(journal, p, targetBookID, err)
		return 0, append(warnings, warning), nil
	}
	return n, warnings, nil
}

// journalDurabilityUnknown records on the journal (and the log) that a planned file
// row was written but its fsync failed, so it is treated as attached, and returns
// the warning for the combine's result. Like the bulk move in CombineBooks.
func (ms *Service) journalDurabilityUnknown(journal *CombineJournal, p virtualFilePlan, cause error) string {
	warning := fmt.Sprintf("the file row for %s was written but its fsync failed: durability unknown (%v); treated as attached", p.fm.FilePath, cause)
	mlog.Error("combine: %s journal=%s", logger.SanitizeLogValue(warning), journal.ID)
	journal.Warnings = append(journal.Warnings, warning)
	if err := ms.putCombineJournal(journal); err != nil {
		mlog.Error("combine: journal %s could not record the unconfirmed write of file row %s: %s",
			journal.ID, p.fm.FileID, logger.SanitizeLogValue(fmt.Sprint(err)))
	}
	return warning
}

// journalFailedAttach records on the journal (and the log) that the write of a
// planned file row failed, and returns the warning for the combine's result. The
// journal is persisted without the record of the move that did not happen; a
// failure to persist it is logged, since the warning itself still reaches the
// result.
func (ms *Service) journalFailedAttach(journal *CombineJournal, p virtualFilePlan, targetBookID string, cause error) string {
	warning := fmt.Sprintf("the file row for %s was not written: %v; book %s has no row for it",
		p.fm.FilePath, cause, targetBookID)
	mlog.Warn("combine: %s journal=%s", logger.SanitizeLogValue(warning), journal.ID)
	journal.Warnings = append(journal.Warnings, warning)
	if err := ms.putCombineJournal(journal); err != nil {
		mlog.Error("combine: file row %s was not written and journal %s could not record it: %s",
			p.fm.FileID, journal.ID, logger.SanitizeLogValue(fmt.Sprint(err)))
	}
	return warning
}

// SoftDeleteBook marks a book as deleted using the MarkedForDeletion flag.
//
// It does NOT fall back to a hard delete when the update fails. It used to,
// on the theory that a zombie non-primary row was worse than no row; but a
// failing UpdateBook means the store is unhealthy, and answering that by
// running DeleteBook on the same store turns "a write failed" into "a book
// and its file rows are gone" — the wrong direction for the one function
// whose job is to keep the loser recoverable. The caller gets the error and
// decides.
func SoftDeleteBook(store BookWriter, bookID string) error {
	// ModifyBook: the two deletion columns are set on the row as it is under
	// the write lock, so a column another writer committed in the meantime is
	// not reverted by a whole-row write of a stale read. (nil, nil) is a book
	// that is already gone, which is not an error.
	if _, err := store.ModifyBook(bookID, func(b *database.Book) error {
		t := true
		now := time.Now()
		b.MarkedForDeletion = &t
		b.MarkedForDeletionAt = &now
		return nil
	}); err != nil {
		return fmt.Errorf("soft-delete %s: %w", bookID, err)
	}
	return nil
}

// IsITunesGhostPath reports whether a book's file path points at the
// iTunes media folder rather than the managed audiobook-organizer library.
func IsITunesGhostPath(p string) bool {
	if p == "" {
		return false
	}
	lower := strings.ToLower(p)
	return strings.Contains(lower, "/itunes media/") || strings.Contains(lower, "/itunes/itunes")
}

// BookCurationScore returns a coarse "how much effort has the user put into
// this entry" score. Higher means more curated.
//
// Signals, each worth one point:
//   - MetadataReviewStatus == "matched" (user explicitly accepted a match)
//   - LastWrittenAt set (tags have been written back to the file)
//   - MetadataUpdatedAt strictly newer than CreatedAt (user-visible metadata
//     field has been edited since the row was created)
func BookCurationScore(b *database.Book) int {
	score := 0
	if b.MetadataReviewStatus != nil && *b.MetadataReviewStatus == "matched" {
		score++
	}
	if b.LastWrittenAt != nil {
		score++
	}
	if b.MetadataUpdatedAt != nil && b.CreatedAt != nil && b.MetadataUpdatedAt.After(*b.CreatedAt) {
		score++
	}
	return score
}

// BookIsBetter returns true if a is a "better" primary version than b.
// Preference order (strongest first):
//  1. Organized library path over iTunes-ghost path
//  2. Higher curation score (user effort beats technical quality)
//  3. M4B over other formats
//  4. Higher bitrate
//  5. Larger file size
func BookIsBetter(a, b *database.Book) bool {
	aGhost := IsITunesGhostPath(a.FilePath)
	bGhost := IsITunesGhostPath(b.FilePath)
	if aGhost != bGhost {
		return !aGhost
	}

	aCur := BookCurationScore(a)
	bCur := BookCurationScore(b)
	if aCur != bCur {
		return aCur > bCur
	}

	aM4B := strings.EqualFold(a.Format, "m4b")
	bM4B := strings.EqualFold(b.Format, "m4b")
	if aM4B != bM4B {
		return aM4B
	}
	aBitrate := 0
	if a.Bitrate != nil {
		aBitrate = *a.Bitrate
	}
	bBitrate := 0
	if b.Bitrate != nil {
		bBitrate = *b.Bitrate
	}
	if aBitrate != bBitrate {
		return aBitrate > bBitrate
	}
	aSize := int64(0)
	if a.FileSize != nil {
		aSize = *a.FileSize
	}
	bSize := int64(0)
	if b.FileSize != nil {
		bSize = *b.FileSize
	}
	return aSize > bSize
}
