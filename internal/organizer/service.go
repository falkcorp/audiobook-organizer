// file: internal/organizer/service.go
// guid: c3d4e5f6-a7b8-c9d0-e1f2-a3b4c5d6e7f8

package organizer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"path/filepath"

	ulid "github.com/oklog/ulid/v2"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/metrics"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/policy"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

// Store is the narrow slice of database.Store required by this package.
// Using sub-interfaces reduces coupling and makes the service testable with a mock.
// OrganizerBookReader reads the book rows the rename/organize passes work from.
type OrganizerBookReader interface {
	GetBookByID(id string) (*database.Book, error)
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	GetBooksByVersionGroup(groupID string) ([]database.Book, error)
	// LiveBookIDsAtPath is BookPathForFiles' check that a folder, or a file no
	// book_file row names, is not another book's path.
	LiveBookIDsAtPath(path string) ([]string, error)
}

// OrganizerBookWriter persists book rows after a move, and flags a book for
// rescan when its files changed underneath it.
type OrganizerBookWriter interface {
	CreateBook(book *database.Book) (*database.Book, error)
	// UpdateBook is kept for the one whole-row write of a book CreateBook
	// just returned; every write of an existing row goes through ModifyBook.
	UpdateBook(id string, book *database.Book) (*database.Book, error)
	// ModifyBook sets the columns a site owns on the stored row under the
	// book's write lock, so a column another writer committed between the
	// organizer's read and its write is kept. See database.BookMutator.
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	MarkNeedsRescan(bookID string) error
	// DeleteBook is here only to roll back a half-built organized copy. It is
	// NOT a general delete path for this package -- CreateOrganizedVersion is
	// the sole caller, and only on a failure it has already logged.
	DeleteBook(id string) error
}

// RelocatingCopyCreator is CreateBook for the organized copy of the book
// originalID, with the follow-up that moves the original's torrents staged in
// the new row's own batch (database.PebbleStore.CreateBookWithRelocation). It is
// its own interface, not part of Store, because Store is what every organize
// caller hands in and database.Store may not grow (TestStoreFlattenedWidth):
// only the single-book organize request needs it, and the audiobooks KeyOrganize
// ServiceDef hands it to Service.SetRelocatingCopyCreator when its store has it.
type RelocatingCopyCreator interface {
	CreateBookWithRelocation(book *database.Book, originalID string) (*database.Book, error)
}

// OrganizerBookFileStore is the per-file half: the organizer repoints file rows
// at their new paths as it moves them.
type OrganizerBookFileStore interface {
	GetBookFiles(bookID string) ([]database.BookFile, error)
	// GetBookFileByPath / BookFilesAtPath answer "which book owns this file?"
	// before an in-place move (refuseUnsafeInPlaceMove, through
	// database.BookFileRowsAtPath).
	GetBookFileByPath(filePath string) (*database.BookFile, error)
	BookFilesAtPath(path string) ([]database.BookFile, error)
	CreateBookFile(file *database.BookFile) error
	UpdateBookFile(id string, file *database.BookFile) error
	// BatchCreateBookFiles writes a book's copied file rows atomically, so a
	// partial failure cannot leave the organized copy owning some of its audio.
	BatchCreateBookFiles(files []*database.BookFile) error
	// GetBookFilesForIDsCore reads every candidate's rows in one call, for the
	// folder scope (scopeBooks, and the per-book re-check in organizeBooksHeld).
	GetBookFilesForIDsCore(bookIDs []string) (map[string][]database.BookFileCore, error)
}

// OrganizerContributorStore reads the author/narrator/tag associations that the
// path templates interpolate. It has no author write: the organized copy's
// credits go to CreateBook with the book row (Book.InheritCredits).
type OrganizerContributorStore interface {
	GetBookAuthors(bookID string) ([]database.BookAuthor, error)
	GetBookNarrators(bookID string) ([]database.BookNarrator, error)
	GetNarratorByID(id int) (*database.Narrator, error)
	GetBookTags(bookID string) ([]string, error)
}

// OrganizerAuditWriter records what an organize run did: the per-change rows,
// and the path history a move can be undone from.
type OrganizerAuditWriter interface {
	CreateOperationChange(change *database.OperationChange) error
	RecordPathChange(change *database.BookPathChange) error
}

// Store is what the organizer service needs from the database: the set of
// methods this package actually calls, established by emptying the interface and
// letting the compiler enumerate every unresolved call, so it is exhaustive
// rather than estimated.
//
// Until 2026-08-18 this embedded nine whole database.* interfaces (BookStore,
// BookFileStore, OperationStore, AuthorStore, SeriesStore, NarratorStore,
// MaintenanceStore, TagStore, PathHistoryStore) -- a transitive surface of 179
// distinct methods, of which the package called 16. Embedding a whole store
// interface is the cheapest thing to write and the most expensive thing to own:
// every method on it becomes reachable from here, and the next person to add a
// call finds it already compiles.
//
// database.OperationStore (30 methods) was in that list for one reason: the
// organizer passed its store to operations.SaveParams (since deleted) and
// operations.ClearState, which declared it. Narrowing those parameters (see
// internal/operations/state.go) is what made this narrowing possible -- a wide parameter propagates
// width to every caller and to every interface those callers declare.
//
// The compile-time assertion below is what proves the concrete store still
// satisfies this. Narrowing an interface can only make it easier to satisfy, so
// no implementation moves.
type Store interface {
	// The four lookups organizer.go's own OrganizerStore requires: rs.db is
	// handed to org.SetStore, so Store must stay assignable to it.
	OrganizerStore

	OrganizerBookReader
	OrganizerBookWriter
	OrganizerBookFileStore
	OrganizerContributorStore
	OrganizerAuditWriter
	// Durable skip records for declined destination conflicts.
	DurableSkipStore
	// CreateOrganizedVersion hands the version group's primary flag on
	// (versionprimary.EnsureSinglePrimary).
	versionprimary.EnsureStore
}

// Compile-time proof that PebbleStore satisfies organizer.Store.
var _ Store = (*database.PebbleStore)(nil)

// ErrFetchSkippedRetired is what the FetchMetadataForBook callback returns,
// wrapped, for a book the metadata fetch refused because it is retired (in the
// trash or merged into another book). Nothing was fetched or written. The
// fetch-first loop counts it as a skip. It is defined here, not borrowed from
// metafetch, because metafetch imports this package.
var ErrFetchSkippedRetired = errors.New("organize: metadata fetch skipped, book is retired")

// Service orchestrates the library organization operation.
type Service struct {
	db            Store
	organizeHooks OrganizeHooks
	// audioRetries remembers when the audio gate last re-measured each failed
	// row (audio_gate_retry.go). Zero value ready.
	audioRetries audioRetryLedger
	// relocatingCopies creates the copy CreateOrganizedVersionFollowTorrents
	// makes. Nil until SetRelocatingCopyCreator, and that method then fails
	// rather than creating a copy that moves no torrent.
	relocatingCopies RelocatingCopyCreator
	// ScanEnqueuer enqueues a background library scan. Wired by the server
	// package after construction to avoid a circular import.
	ScanEnqueuer func(ctx context.Context) error

	// ResolveLibraryCopy maps a protected original to its library copy (the
	// resolver the single-book organize uses). Batch organize acts on the
	// original itself, but LOCKS the pair {original, copy}: a library copy
	// whose tags were rewritten no longer shares the original's file hash, so
	// the organizer's same-hash backstop can miss it and the organize lands
	// beside it, and the scanner only locks the pair through their version
	// group, which it does not lock whole past its cap. Nil locks the book
	// alone. Set by the server package after construction.
	ResolveLibraryCopy LibraryCopyResolver

	// ApplyOrganizedFileMetadata applies metadata from an organized file to a Book.
	// Set by the server package after construction.
	ApplyOrganizedFileMetadata func(book *database.Book, newPath string)

	// ComputeITunesPath computes the iTunes-compatible path for a file.
	// Breaks the metafetch import cycle.
	ComputeITunesPath func(filePath string) string

	// FetchMetadataForBook fetches metadata for a book by ID.
	// Returns (result, error). Breaks the metafetch import cycle.
	// ctx is threaded so a cancelled organize op aborts an in-flight external
	// metadata fetch promptly.
	//
	// Organize works through the library with nobody picking a book, so the
	// wiring fetches Unattended (metafetch.FetchIntent). A book the fetch
	// refuses as retired comes back wrapped around ErrFetchSkippedRetired, which
	// the fetch-first loop counts as a skip rather than a failure.
	FetchMetadataForBook func(ctx context.Context, bookID string) (any, error)

	// VersionGroupLocker takes a key in the server's file-work lock table
	// (writeBackPathLocks, which metafetch shares through SetPathLocker) and
	// returns its release. CreateOrganizedVersion holds the book's
	// version-group key (VersionGroupLockKey) with it while it makes a
	// version, the key metafetch holds while it looks up or makes a library
	// copy, so the two never make copies for one group at once and metafetch
	// never finds a version this service is still writing. Set by the server;
	// nil takes no lock. metafetch's own organize service leaves it nil:
	// metafetch already holds the key when it calls CreateOrganizedVersion,
	// and the table is not reentrant.
	VersionGroupLocker func(key string) func()
}

// VersionGroupLockKey is the lock-table key of book's version group:
// "vg:"+VersionGroupID, or "vg:book:"+ID for a book with no group yet (never
// "book:<id>", which is metafetch's per-book key). Every version of one book
// shares a group, so every maker of a version of one book takes the same key.
// A book with no group has no sibling to race, and CreateOrganizedVersion
// gives it a fresh group, keyed by that group from then on.
//
// The key is a LEAF in the file-work lock order (metafetch's lockBook): no key
// is ever taken while it is held, so taking it under any other key closes no
// cycle.
func VersionGroupLockKey(book *database.Book) string {
	if book.VersionGroupID != nil && *book.VersionGroupID != "" {
		return "vg:" + *book.VersionGroupID
	}
	return "vg:book:" + book.ID
}

// SetOrganizeHooks sets optional hooks that are propagated to every
// Organizer instance created by this service.
// ErrAuthorUnresolved is returned when a rename/organize is refused because
// the book's author would resolve to the "Unknown Author" placeholder. The
// caller should surface "resolve metadata first" rather than renaming.
var ErrAuthorUnresolved = errors.New("author unresolved — metadata fetch must resolve the author before organize renames this book")

func (orgSvc *Service) SetOrganizeHooks(hooks OrganizeHooks) {
	orgSvc.organizeHooks = hooks
}

// newOrganizer creates an Organizer with the service's hooks pre-wired.
func (orgSvc *Service) newOrganizer() *Organizer {
	org := NewOrganizer(&config.AppConfig)
	// Wire the store so AuthorID/SeriesID resolve in path templates. Without
	// this every service-path organize treated slim books as authorless —
	// see OrganizerStore's doc comment.
	org.SetStore(orgSvc.db)
	if orgSvc.organizeHooks != nil {
		org.SetHooks(orgSvc.organizeHooks)
	}
	return org
}

// NewService creates a new Service.
func NewService(db Store) *Service {
	memos, _ := db.(database.ImportMemoStore)
	return &Service{
		db:           db,
		audioRetries: audioRetryLedger{memos: memos},
		// Default no-ops for optional callbacks
		ApplyOrganizedFileMetadata: func(book *database.Book, newPath string) {},
		ComputeITunesPath:          func(_ string) string { return "" },
		FetchMetadataForBook:       func(_ context.Context, _ string) (any, error) { return nil, nil },
	}
}

// SetRelocatingCopyCreator wires the writer CreateOrganizedVersionFollowTorrents
// uses for the copy's row. the audiobooks KeyOrganize ServiceDef sets it, from the
// store when the store has the method (the production *database.PebbleStore does).
func (orgSvc *Service) SetRelocatingCopyCreator(c RelocatingCopyCreator) { orgSvc.relocatingCopies = c }

// ErrRelocatingCopyCreatorNotWired is what CreateOrganizedVersionFollowTorrents
// returns on a Service nobody gave a RelocatingCopyCreator: the copy is not
// created, so no file is left without its torrent follow-up.
var ErrRelocatingCopyCreatorNotWired = errors.New("organize: no relocating copy creator wired (Service.SetRelocatingCopyCreator)")

// Request describes an organize operation request.
type Request struct {
	// FolderPath, when non-nil, restricts the run to books whose files all
	// lie inside this folder: every live book_file row AND a non-empty
	// book.file_path, since some organize branches act on one and some on the
	// other (folderScope.admit). Books with some of those inside and some
	// outside are held back and counted (OutcomeStraddlesFolderScope,
	// OutcomeFilePathOutsideFolderScope), and each book is re-checked as it is
	// just before its organize (OutcomeLeftFolderScope when nothing is inside
	// any more; see organizeBooksHeld). nil means no folder restriction. A
	// non-nil value that is empty, relative, or contains ".." fails the run
	// with ErrInvalidFolderScope instead of widening it (see newFolderScope).
	// "/" is accepted and every absolute path is inside it, so "/" means every
	// book that has a file to organize: the whole library, asked for
	// explicitly. Combined with BookIDs, both must hold. The scope limits
	// which books are organized, not where they go: targets are still
	// written under the library root, and an in-place organize may remove
	// now-empty folders above the scope folder, up to the library root.
	FolderPath         *string
	Priority           *int
	FetchMetadataFirst bool
	OperationID        string
	// BookIDs, when non-nil, restricts the run to these books. A non-nil EMPTY
	// slice means "these zero books" and organizes nothing: an explicit scope
	// that resolved to nothing must not fall back to the whole library.
	BookIDs []string
	// LockBooksAgainstScan makes every book write of the run happen under the
	// book's lock (internal/booklock: its core ref, then its per-book scan
	// lock, L0): each book's whole OrganizeOneBook + CommitLanding span, each
	// FetchMetadataFirst fetch, and each already-correct stamp. So a library
	// scan cannot read and merge a book while its files are being moved and
	// its version row written, and a per-item job (PerItem(books)) never
	// writes it at the same time. Set by the library.organize op and by the
	// post-scan auto-organize hook, which runs after the scan has released
	// every book it processed (ProcessBooksParallel has returned), so it
	// waits only on other runs' holds. The batch lock set is the book, its
	// library copy, their version groups and the id the organized copy will
	// be created under (Landing.CopyID).
	LockBooksAgainstScan bool
	// KeepPlacedBooks leaves a book where it is when it is already organized
	// inside RootDir, even if its metadata now names another path; it is counted
	// as OutcomeAlreadyPlaced. A book under RootDir that was never organized
	// still gets its first placement. Set by the post-scan auto-organize hook:
	// a scan reads files, and renaming the library because a pattern, a title or
	// an occupied name differs is library.organize's job. On 2026-12-21 a scan
	// batch renamed 200 placed books, 67 of them only from one _copyN name to
	// another.
	//
	// It also limits the run to books that still wait for a first placement
	// (AwaitsFirstPlacement): a hidden original, or a book that was organized
	// before, gets no new library copy.
	KeepPlacedBooks bool
	// RequireReadableAudio holds back a book whose audio shows a recorded file
	// fault: a present book_file whose duration probes failed (it has failed at
	// least once, up to the ceiling database.DeepScanMaxAttempts), or no duration
	// at all. The decision is made from the present book_file rows' recorded
	// duration state, not from Book.Duration: a row that was never probed is
	// probed once, bounded, inside the filter and the result is stored, and an
	// ESTIMATED duration (fileSize / bitrate, as a half-downloaded preallocated
	// file gives) is not a duration. Each held book is counted as
	// OutcomeUnreadableAudio.
	//
	// The gate applies to books outside RootDir only: it exists to stop a
	// partial download being copied into the library, and a book already under
	// RootDir that needs a rename moves no new bytes in, so a recorded fault
	// does not hold it.
	//
	// A held book is re-evaluated by every later scan that walks its folder (the
	// scan hands the hook every book it walked, unchanged ones included, and the
	// scheduled library scan walks every enabled import path), and by the next
	// organize run that includes it. It passes when its rows have a measured
	// duration, which happens three ways without anyone acting: a scan re-reads
	// the file after it changed (a finished download); the gate measures a row
	// again, which it does for a row with a recorded probe failure that has
	// attempts left and for one whose ceiling was reached through timeouts, at
	// most once per audioRetryMinInterval per row and within the run's probe
	// budget; or the duration backfill (maintenance.duration-backfill, manual)
	// measures it. A row at the attempt ceiling for a reason other than a
	// timeout stays held until an explicit ResetDuration.
	//
	// Set by the post-scan auto-organize hook, which copies whatever the scan
	// just created into the library: a file of a torrent still downloading, or
	// one whose audio does not read, would otherwise be copied (and
	// version-linked) as if it were a whole book. Other callers that go through
	// the post-scan hook, such as library.import, are gated like a scan.
	//
	// library.organize sets it for every automatic or bulk run (the scheduled
	// task, a run with no book IDs, import's auto_organize follow-up) and leaves
	// it false when a person named the books: their choice stands
	// (server.organizeEnforcesAudioGate).
	RequireReadableAudio bool
	// RequireConfirmedMetadata leaves a book where it is, copied in or renamed,
	// until its match was applied or a person set its title, author or series
	// (database.DetailsConfirmed): the library's names come from those details,
	// and unconfirmed ones are often a folder name or another book's. Each held
	// book is counted as OutcomeNeedsMetadata; one already in its place is
	// stamped as before. Set for the same runs as RequireReadableAudio: every
	// automatic or bulk one, not one over books a person named.
	RequireConfirmedMetadata bool
}

// Stats holds organize operation statistics.
type Stats struct {
	Organized      int
	ReOrganized    int
	AlreadyCorrect int
	Skipped        int // soft-deleted / non-primary / missing file skips
	Failed         int
	Total          int
	// Collisions counts outcomes by category (the Outcome* constants in
	// inplace_collision.go): occupied destinations adopted or suffixed, pairs
	// declined with a durable skip, and books held back before trying. The
	// post-scan hook forwards it to the scan op result.
	Collisions map[string]int
	// Held counts the books the filter held back before trying, by reason (the
	// Outcome* constants: OutcomeUnreadableAudio, OutcomePlaceholderSkipped,
	// OutcomeVersionGroupUnreadable and the folder-scope outcomes). They are not
	// in Organized, Skipped or Failed, and they are not in Total, which counts the
	// books the run attempted; they are also added to Collisions, which is how the
	// post-scan hook forwards them. Held is what the library.organize result and
	// the organize_summary row report. Nil when nothing was held.
	Held map[string]int
	// Canceled records that the run stopped early because ctx was cancelled or
	// the operation was cancelled from the UI. Without it the summary said
	// "Organize complete" for a run that had been deliberately stopped, which
	// is indistinguishable from one that genuinely finished.
	Canceled bool
}

// PerformOrganizeWithID executes organization with checkpoint support.
func (orgSvc *Service) PerformOrganizeWithID(ctx context.Context, opID string, req *Request, log logger.Logger) error {
	req.OperationID = opID
	err := orgSvc.PerformOrganize(ctx, req, log)
	_ = operations.ClearState(ctx)
	return err
}

// PerformOrganize executes the library organization operation
func (orgSvc *Service) PerformOrganize(ctx context.Context, req *Request, log logger.Logger) error {
	_, err := orgSvc.PerformOrganizeStats(ctx, req, log)
	return err
}

// PerformOrganizeStats is PerformOrganize returning the run's Stats too, so a
// caller that reports outcomes (the post-scan hook, onto the scan op result)
// does not re-derive them from log lines. Stats is nil only when the run
// failed before organizing anything.
func (orgSvc *Service) PerformOrganizeStats(ctx context.Context, req *Request, log logger.Logger) (*Stats, error) {
	log.Info("Starting file organization")

	// Validate the scope before anything else touches disk or the store.
	scope, err := newFolderScope(req.FolderPath)
	if err != nil {
		log.Error("Organize refused: %v", err)
		return nil, err
	}

	// No database archive here. The pre-organize backup (core backup's
	// Ensure(6h, "pre:books.organize")) ran at the start of every organize
	// pass, ~11,000 a day on prod because the scan organizes after nearly every
	// batch, and the first pass past 6h wrote a full ~18 GB archive in ~40
	// minutes while holding the backup lock, so every other organize in that
	// window logged a failed backup and ran with none anyway (prod journal,
	// 2026-12-20). The daily scheduled archive is the disaster copy; a cheap
	// per-run restore point replaces this (plan 2026-12-20, restore points).
	// A run canceled or stood down before it started stops here, before the
	// metadata fetch below starts writing books.
	if ctx.Err() != nil {
		return nil, fmt.Errorf("organize stopped before it started: %w", context.Cause(ctx))
	}

	// Get the candidate books: the BookIDs and/or FolderPath scope applied
	// where the set is built, so nothing below (the metadata fetch, the filter,
	// the organize) can see a book the caller did not scope in.
	allBooks, scopeHeld, err := orgSvc.loadCandidates(req, scope, "Loading library", log)
	if err != nil {
		return nil, err
	}

	logMsg := fmt.Sprintf("Fetched %d total books from database", len(allBooks))
	log.Info("%s", logMsg)
	log.Debug("Organize: %s", logMsg)

	// Optional: fetch metadata before organizing to normalize author names
	if req.FetchMetadataFirst {
		log.Info("Fetching metadata before organizing...")
		enriched := 0
		retiredSkipped := 0
		// A fetch over many books is a bulk write: each fetched book's cover
		// embed and tag write keep no .bak-* sibling (owner decision D69).
		// With create_backups on, a backup per file would hold a full copy of
		// every fetched file until the backup-cleanup sweep runs. The fetch
		// queues its file work with this ctx, so the opt-out reaches it.
		fetchCtx := tagger.WithoutBackup(ctx)
		// A sequential network call per book over the whole library, and it had
		// no progress calls either — the longest silent window of the three.
		// Stamped per book because the total IS known here, unlike the paging
		// loops above.
		for i := range allBooks {
			book := &allBooks[i]
			log.UpdateProgress(i+1, len(allBooks), fmt.Sprintf("Fetching metadata: %d/%d", i+1, len(allBooks)))
			if book.CoverURL != nil {
				continue // already enriched
			}
			var fetchErr error
			if req.LockBooksAgainstScan {
				// The fetch writes the book and, for a protected original,
				// its library copy: the same set an organize of it locks.
				release, lerr := orgSvc.lockBatchBook(book, "", func(ids []string) (func(), error) {
					return booklock.Hold(ctx, ids...)
				})
				if lerr != nil {
					if ctx.Err() != nil {
						break
					}
					log.Warn("Organize: %s not locked for its metadata fetch, not fetched: %v", book.ID, lerr)
					continue
				}
				func() {
					defer release()
					_, fetchErr = orgSvc.FetchMetadataForBook(fetchCtx, book.ID)
				}()
			} else {
				_, fetchErr = orgSvc.FetchMetadataForBook(fetchCtx, book.ID)
			}
			switch {
			case fetchErr == nil:
				enriched++
			case errors.Is(fetchErr, ErrFetchSkippedRetired):
				// A retired book is not fetched, and is not a failed fetch.
				retiredSkipped++
			}
		}
		if retiredSkipped > 0 {
			log.Info("Metadata enriched for %d books, %d retired books skipped", enriched, retiredSkipped)
		} else {
			log.Info("Metadata enriched for %d books", enriched)
		}

		// Re-fetch the books since metadata may have changed. Through the same
		// loader, so the reload is scoped exactly like the first load: it
		// used to re-page the WHOLE library here, which silently undid any
		// BookIDs scope for every FetchMetadataFirst run.
		allBooks, scopeHeld, err = orgSvc.loadCandidates(req, scope, "Reloading library after metadata", log)
		if err != nil {
			return nil, fmt.Errorf("failed to re-fetch books after metadata: %w", err)
		}
	}

	// Filter books that need organizing
	booksToOrganize, alreadyCorrect, heldBack := orgSvc.filterBooksNeedingOrganization(allBooks, log, filterOptions{requireReadableAudio: req.RequireReadableAudio, keepPlacedBooks: req.KeepPlacedBooks, requireConfirmed: req.RequireConfirmedMetadata})

	logMsg = fmt.Sprintf("Found %d books that need organizing, %d already correct (out of %d total)",
		len(booksToOrganize), len(alreadyCorrect), len(allBooks))
	log.Info("%s", logMsg)
	log.Debug("Organize: %s", logMsg)

	// Perform organization
	var recheck *runRecheck
	if req.RequireReadableAudio || req.RequireConfirmedMetadata {
		recheck = &runRecheck{rootDir: heldBack.rootDir, audio: req.RequireReadableAudio, confirmed: req.RequireConfirmedMetadata}
	}
	held := heldBack.counts()
	for outcome, n := range scopeHeld {
		if n > 0 {
			held[outcome] += n
		}
	}
	stats := orgSvc.organizeBooksHeld(ctx, booksToOrganize, alreadyCorrect, log, req.OperationID, req.LockBooksAgainstScan, scope, held, recheck)
	for outcome, n := range held {
		stats.addCollision(outcome, n)
	}
	if req.KeepPlacedBooks && req.BookIDs != nil && scope == nil {
		orgSvc.addLateFiles(ctx, allBooks, req, log)
	}

	return stats, organizeOutcomeError(stats)
}

// loadCandidates builds the set of books a run may touch. req.BookIDs (when
// non-nil) names them directly; otherwise every book is paged in. req.FolderPath
// (scope non-nil) is then applied to that set, so the two compose as an
// intersection. progressLabel prefixes the "N books" progress stamp of the
// paged read. held counts the books the folder scope held back, by outcome.
func (orgSvc *Service) loadCandidates(req *Request, scope *folderScope, progressLabel string, log logger.Logger) (books []database.Book, held heldBackByScope, err error) {
	const fetchPageSize = 1000
	if req.BookIDs != nil {
		// A caller can name one book several times: a scan does, once for every
		// group of files it read in a folder. Two workers would each make a
		// library copy of it.
		seen := make(map[string]bool, len(req.BookIDs))
		for _, id := range req.BookIDs {
			if seen[id] {
				continue
			}
			seen[id] = true
			book, getErr := orgSvc.db.GetBookByID(id)
			if getErr != nil || book == nil {
				log.Warn("Book %s not found, skipping", id)
				continue
			}
			books = append(books, *book)
		}
	} else {
		for offset := 0; ; offset += fetchPageSize {
			// GetAllBooksCore: under prod's memdb-backed default, GetAllBooks
			// already returned heavy-field-nil'd (Description/BookSig*/
			// Author/Series) projections here, and expandPattern already
			// falls back to AuthorID/SeriesID lookups when Author/Series are
			// nil (see organizer.go) — so ToBook() is a lossless read-only
			// projection for this call site, not a behavior change.
			page, fetchErr := orgSvc.db.GetAllBooksCore(fetchPageSize, offset)
			if fetchErr != nil {
				log.Error("Failed to fetch books: %s", fetchErr.Error())
				return nil, nil, fmt.Errorf("failed to fetch books: %w", fetchErr)
			}
			for i := range page {
				books = append(books, page[i].ToBook())
			}
			// Stamp per page. This loop pulls the whole library in 1,000-book
			// pages and had no progress calls at all, so on a large library it
			// was a second silent window after the backup — same failure mode,
			// same watchdog. Total 0 (indeterminate) because the row count is
			// not known until the last short page arrives. Not (0, 1): every
			// progress bar in web/src renders total > 0 as a determinate bar,
			// so total 1 showed the op as "0/1" stuck at 0% -- the same value
			// the scanner's phases use for "unknown" is 0 (scanner.go,
			// discovery phase). total 0 still stamps the watchdog clock:
			// reporter_db.UpdateProgress touches it before reading any value.
			log.UpdateProgress(0, 0, fmt.Sprintf("%s: %d books", progressLabel, len(books)))
			if len(page) < fetchPageSize {
				break
			}
		}
	}
	if scope == nil {
		return books, nil, nil
	}
	total := len(books)
	books, held, err = orgSvc.scopeBooks(books, scope)
	if err != nil {
		return nil, nil, err
	}
	log.Info("Folder scope %s: %d of %d candidate books in scope; held back: %d straddling the folder boundary, %d with file_path outside it",
		scope.root, len(books), total, held[OutcomeStraddlesFolderScope], held[OutcomeFilePathOutsideFolderScope])
	return books, held, nil
}

// organizeOutcomeError converts a finished run's Stats into the error
// PerformOrganize returns, or nil when the run genuinely succeeded.
//
// This exists as its own function because PerformOrganize used to end in an
// unconditional `return nil`: every book could fail and the caller still saw
// success, so the operation was marked succeeded and nothing upstream had any
// way to learn otherwise. Making the rule a pure function means the policy can
// be stated and tested directly instead of being implied by the last line of a
// long method.
//
// The rule, deliberately:
//
//   - Cancelled runs report cancellation FIRST, and are never reported as
//     failures. A cancelled run has an unknown outcome rather than a bad one —
//     the books it never reached are neither organized nor failed — so calling
//     it a failure would be its own misreport.
//   - Only TOTAL failure is an error. A partial failure stays a success, so a
//     run where 1 book of 3000 fails is not reported as a failed operation;
//     the count is carried by the summary line and the organize_summary row.
//     "Total" means at least one book failed and NOT ONE was organized,
//     re-organized, or confirmed already-correct.
//   - A run that organized nothing because there was nothing to do (all zero)
//     is a success, not a failure.
//
// formatOrganizeSummary builds the one-line summary a person actually reads.
//
// stats.Failed is in this line deliberately. It used to appear ONLY in the
// organize_summary operation-change row and never in the logged message, so a
// run in which every single book failed printed
//
//	Organize complete: 0 organized, 0 re-organized, 0 already correct (stamped), 0 skipped
//
// which reads as a harmless no-op rather than a total failure. The verb is
// conditional for the same reason: a cancelled run also said "complete", which
// is indistinguishable from one that actually finished.
func formatOrganizeSummary(stats *Stats) string {
	verb := "complete"
	if stats.Canceled {
		verb = "CANCELED"
	}
	line := fmt.Sprintf("Organize %s: %d organized, %d re-organized, %d already correct (stamped), %d skipped, %d FAILED, %d total",
		verb, stats.Organized, stats.ReOrganized, stats.AlreadyCorrect, stats.Skipped, stats.Failed, stats.Total)
	// Held books are not in Total (the run never attempted them), so a run that
	// held every book would otherwise read "0 total", a no-op.
	if n := stats.heldTotal(); n > 0 {
		line += fmt.Sprintf(", %d HELD BACK (%s)", n, formatCollisionTally(stats.Held))
	}
	return line
}

// AutoSummary separates the scan input from the filtered work and actual move outcomes.
func (s *Stats) AutoSummary(submitted int) string {
	held := s.heldTotal()
	moved := s.Organized + s.ReOrganized
	line := fmt.Sprintf("%d submitted, %d held, %d filtered, %d candidates, %d skipped, %d unchanged, %d attempted, %d organized, %d failed",
		submitted, held, max(0, submitted-held-s.Total), s.Total, s.Skipped, s.AlreadyCorrect, moved+s.Failed, moved, s.Failed)
	if reasons := formatCollisionTally(s.Collisions); reasons != "" {
		line += " (" + reasons + ")"
	}
	return line
}

// heldTotal is the number of books the filter held back, over every reason.
func (s *Stats) heldTotal() int {
	n := 0
	for _, c := range s.Held {
		n += c
	}
	return n
}

// formatHeldDetail renders the organize_summary row's per-reason held counts as
// " held_<reason>:<n>" fields in a stable order, or "" when none were held. The
// row's fields are space separated key:value pairs, so the reason is a key.
func formatHeldDetail(held map[string]int) string {
	keys := make([]string, 0, len(held))
	for k, n := range held {
		if n > 0 {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, " held_%s:%d", k, held[k])
	}
	return b.String()
}

// ErrOrganizeCanceled marks the error returned by a cancelled run, so callers
// can tell "the user stopped this" apart from "this went wrong".
//
// Without it, making cancellation return an error would simply have swapped one
// misreport for another: the caller in library_core_ops.go marks any non-nil
// error as "failed", so a deliberate cancel would have been recorded as a
// failure. (The v2 registry worker already gets this right — it checks
// ctxCanceled BEFORE runErr — but the operation's own logged status did not.)
var ErrOrganizeCanceled = errors.New("organize canceled")

func organizeOutcomeError(stats *Stats) error {
	if stats == nil {
		return nil
	}
	if stats.Canceled {
		return fmt.Errorf("%w after %d organized, %d re-organized, %d failed, of %d total",
			ErrOrganizeCanceled, stats.Organized, stats.ReOrganized, stats.Failed, stats.Total)
	}
	if stats.Failed > 0 && stats.Organized == 0 && stats.ReOrganized == 0 && stats.AlreadyCorrect == 0 {
		return fmt.Errorf("organize failed for all %d books attempted (of %d total); see the organize_summary operation change for per-book errors",
			stats.Failed, stats.Total)
	}
	return nil
}

func (orgSvc *Service) FilterBooksNeedingOrganization(allBooks []database.Book, log logger.Logger) ([]database.Book, []database.Book) {
	toOrganize, alreadyCorrect, _ := orgSvc.filterBooksNeedingOrganization(allBooks, log, filterOptions{})
	return toOrganize, alreadyCorrect
}

// filterHeldBack counts books the organize filter held back for a reason the
// run's summary must report, not just log: each becomes a Stats.Collisions
// outcome, which the summary line's tally prints.
type filterHeldBack struct {
	placeholderTitle       int // OutcomePlaceholderSkipped
	versionGroupUnreadable int // OutcomeVersionGroupUnreadable
	unreadableAudio        int // OutcomeUnreadableAudio
	alreadyPlaced          int // OutcomeAlreadyPlaced
	copyInTrash            int // OutcomeCopyInTrash
	needsMetadata          int // OutcomeNeedsMetadata

	// rootDir is the library root the filter judged every book against. The run
	// reuses it (runRecheck) so the filter and the per-book re-check agree on
	// which books were inside the library without a second config read.
	rootDir string
}

// counts is the held-back books by outcome, omitting reasons that held none.
func (h filterHeldBack) counts() map[string]int {
	out := make(map[string]int)
	for outcome, n := range map[string]int{
		OutcomePlaceholderSkipped:     h.placeholderTitle,
		OutcomeVersionGroupUnreadable: h.versionGroupUnreadable,
		OutcomeAlreadyPlaced:          h.alreadyPlaced,
		OutcomeCopyInTrash:            h.copyInTrash,
		OutcomeUnreadableAudio:        h.unreadableAudio,
		OutcomeNeedsMetadata:          h.needsMetadata,
	} {
		if n > 0 {
			out[outcome] = n
		}
	}
	return out
}

// filterOptions are the run-level switches of the organize filter.
type filterOptions struct {
	// requireReadableAudio is Request.RequireReadableAudio.
	requireReadableAudio bool
	// keepPlacedBooks is Request.KeepPlacedBooks.
	keepPlacedBooks bool
	// requireConfirmed is Request.RequireConfirmedMetadata.
	requireConfirmed bool
}

// filterBooksNeedingOrganization is FilterBooksNeedingOrganization plus the
// counts of books held back that PerformOrganizeStats reports as outcomes.
func (orgSvc *Service) filterBooksNeedingOrganization(allBooks []database.Book, log logger.Logger, opts filterOptions) ([]database.Book, []database.Book, filterHeldBack) {
	// One read of the library root for the whole filter: every book is judged against
	// the same RootDir, and the read is not repeated per book.
	rootDir := libroot.Dir()
	alreadyCorrect := make([]database.Book, 0)
	skippedMissingFiles := 0
	skippedDeleted := 0
	skippedUnresolvedAuthor := 0
	skippedPlaceholderTitle := 0
	skippedVersionGroupUnreadable := 0
	skippedUnreadableAudio := 0
	skippedAlreadyPlaced := 0
	skippedCopyInTrash := 0
	trash := trashedGroups{db: orgSvc.db}
	// placeable are the books with files to place, before the gates on what is
	// known about them. candidates are those that cleared every gate but the
	// audio gate, in order. The audio gate runs over the ones outside RootDir afterwards on a
	// bounded pool (audioGate.evaluate), because it reads the store for every one
	// and measures some of them; the order they were found in is the order they
	// are organized in.
	placeable := make([]database.Book, 0)
	for i, book := range allBooks {
		// Update progress during filtering so the UI doesn't show 0/0
		if i%500 == 0 || i == len(allBooks)-1 {
			log.UpdateProgress(i, len(allBooks), fmt.Sprintf("Scanning: %d/%d books", i, len(allBooks)))
		}

		// Skip soft-deleted books
		if database.IsInTrash(&book) {
			skippedDeleted++
			continue
		}

		// A scan reads books it does not own the fate of: the hidden original of
		// a library copy somebody trashed, for one. Those keep their state.
		if opts.keepPlacedBooks && !AwaitsFirstPlacement(&book) {
			if !database.EffectiveIsPrimaryVersion(book.IsPrimaryVersion) {
				continue
			}
			if !bookIsInLibrary(&book, rootDir) {
				skippedAlreadyPlaced++
				log.Debug("Organize: %s was organized before: this run makes no new library copy of it", book.ID)
				continue
			}
		}

		// Skip non-primary versions — unless they're the only version in their VG
		// (i.e., no organized primary copy exists yet)
		if book.IsPrimaryVersion != nil && !*book.IsPrimaryVersion {
			if book.VersionGroupID != nil && *book.VersionGroupID != "" {
				vgBooks, vgErr := orgSvc.db.GetBooksByVersionGroup(*book.VersionGroupID)
				if vgErr != nil {
					// Fail closed. An unreadable group is not "a group with no
					// primary": organizing this row could add a second primary to a
					// group that already has one. Until 2026-09-12 a read error fell
					// through to organize. The next run retries. Counted, so the
					// run's summary reports it rather than only a log line.
					skippedVersionGroupUnreadable++
					log.Warn("Organize: skipping non-primary %s: could not read version group %s: %v",
						book.ID, *book.VersionGroupID, vgErr)
					continue
				}
				hasPrimary := false
				for _, vb := range vgBooks {
					if vb.IsPrimaryVersion != nil && *vb.IsPrimaryVersion {
						hasPrimary = true
						break
					}
				}
				if hasPrimary {
					continue // Has a primary version — skip this non-primary
				}
				// GetBooksByVersionGroup leaves trashed members out, so "no
				// primary" may mean its library copy was thrown away. A new
				// copy would bring that book back; restoring it is how to.
				inTrash, trashErr := trash.has(*book.VersionGroupID)
				if trashErr != nil {
					skippedVersionGroupUnreadable++
					log.Warn("Organize: skipping non-primary %s: could not read the trash for version group %s: %v",
						book.ID, *book.VersionGroupID, trashErr)
					continue
				}
				if inTrash {
					skippedCopyInTrash++
					log.Debug("Organize: skipping non-primary %s: another version of it is in the trash", book.ID)
					continue
				}
				// No primary exists yet — allow organize to create one
			} else {
				continue
			}
		}
		// If already in root directory, check if path needs updating based on current metadata
		if bookIsInLibrary(&book, rootDir) {
			needsReOrganize, err := orgSvc.bookNeedsReOrganize(&book, log)
			if err != nil {
				log.Debug("Organize: Cannot compute target for %s: %s", book.Title, err.Error())
				continue
			}
			if !needsReOrganize {
				// Already in correct location — collect for stamping, don't log individually
				alreadyCorrect = append(alreadyCorrect, book)
				continue
			}
			if opts.keepPlacedBooks && book.LibraryState != nil && *book.LibraryState == "organized" {
				skippedAlreadyPlaced++
				log.Debug("Organize: %s stays at %s: this run does not move organized books", book.ID, book.FilePath)
				continue
			}
			log.Info("Organize: Book in RootDir needs re-organization: %s", book.Title)
			// Fall through to include in organize list
		}
		// Quick check: skip if file_path is empty
		if book.FilePath == "" {
			continue
		}
		// For books outside RootDir, rely on book_files to determine readiness.
		// Avoid os.Stat on 140K+ paths during filter — that was the main bottleneck.
		// organizeBook() will skip individual missing files when it runs.
		if !bookIsInLibrary(&book, rootDir) {
			bookFiles, bfErr := orgSvc.db.GetBookFiles(book.ID)
			if bfErr != nil || len(bookFiles) == 0 {
				// No book_files: can't organize without knowing which files to copy.
				log.Debug("Organize: Skipping %s — no book_files in DB", book.Title)
				skippedMissingFiles++
				continue
			}
			// Count how many active (non-missing) book files exist
			activeCount := 0
			for _, bf := range bookFiles {
				if bf.FilePath != "" && !bf.Missing {
					activeCount++
				}
			}
			if activeCount == 0 {
				log.Debug("Organize: Skipping %s — all book_files marked missing", book.Title)
				skippedMissingFiles++
				continue
			}
		}
		placeable = append(placeable, book)
	}
	skippedNeedsMetadata := 0
	if opts.requireConfirmed {
		total := len(placeable)
		placeable = orgSvc.confirmedOnly(placeable, opts.keepPlacedBooks, log)
		skippedNeedsMetadata = total - len(placeable)
	}
	candidates := make([]database.Book, 0, len(placeable))
	for _, book := range placeable {
		// Author gate: a rename/copy for a book with no resolvable author
		// would bake "Unknown Author" into the target path — the 2026-08-11
		// mass-reorganize mechanism. Defer these until metadata resolution
		// gives them a real author. (Books already sitting under the
		// placeholder stay put rather than being re-cemented.)
		if !orgSvc.newOrganizer().HasResolvedAuthor(&book) {
			skippedUnresolvedAuthor++
			continue
		}
		// Title gate, for the same reason: an empty or placeholder title
		// ("Unknown Title", "Unknown Author", a narrator placeholder) computes
		// the same degenerate path as every other such book, so all but the
		// first collide. Defer until metadata gives it a real title.
		if IsPlaceholderTitle(book.Title) {
			skippedPlaceholderTitle++
			continue
		}
		// Audio gate (Request.RequireReadableAudio): last, so only a book that
		// would otherwise be organized is counted. A book with a recorded file
		// fault, or no duration at all, is not copied into the library. It is
		// looked at again on every later run (see Request.RequireReadableAudio for
		// what releases it).
		candidates = append(candidates, book)
	}
	var heldSample []string
	booksToOrganize := candidates
	if opts.requireReadableAudio {
		// The gate exists to stop a partial download being copied INTO the
		// library, so it applies to books outside RootDir only. A book already
		// inside it is renamed in place (bookNeedsReOrganize above): no bytes are
		// copied, and a recorded probe fault does not make its rename unsafe.
		// Holding it would leave a library book un-renamed because of a file
		// fault that is the scanner's and the backfill's to resolve, not the
		// organize's.
		var gated []database.Book
		for i := range candidates {
			if !bookIsInLibrary(&candidates[i], rootDir) {
				gated = append(gated, candidates[i])
			}
		}
		gate := &audioGate{svc: orgSvc, probesLeft: maxAudioGateProbesPerRun}
		gatedReasons := gate.evaluate(gated, log)
		gate.dropPlaced(log)
		booksToOrganize = make([]database.Book, 0, len(candidates))
		next := 0 // gated and gatedReasons are in candidates' order
		for i := range candidates {
			if bookIsInLibrary(&candidates[i], rootDir) {
				booksToOrganize = append(booksToOrganize, candidates[i])
				continue
			}
			reason := gatedReasons[next]
			next++
			if reason == "" {
				booksToOrganize = append(booksToOrganize, candidates[i])
				continue
			}
			skippedUnreadableAudio++
			log.Debug("Organize: holding back %s: %s", candidates[i].ID, reason)
			if len(heldSample) < heldSampleSize {
				heldSample = append(heldSample, candidates[i].ID+": "+reason)
			}
		}
	}
	if skippedUnreadableAudio > 0 {
		log.Warn("Organize: Held back %d book(s) with a recorded audio fault (a file whose duration probe failed, or no duration at all); every later run considers them again, re-measuring a failed row at most once per %s up to the attempt ceiling, and they pass once a measurement succeeds or a scan re-reads a changed file (sample: %s)",
			skippedUnreadableAudio, audioRetryMinInterval, logger.SanitizeLogValue(strings.Join(heldSample, "; ")))
	}
	if skippedUnresolvedAuthor > 0 {
		log.Info("Organize: Deferred %d book(s) with unresolved author — run metadata fetch, then organize renames them properly", skippedUnresolvedAuthor)
	}
	if skippedPlaceholderTitle > 0 {
		log.Info("Organize: Deferred %d book(s) with an empty or placeholder title — run metadata fetch, then organize files them properly", skippedPlaceholderTitle)
	}
	if skippedDeleted > 0 {
		log.Info("Organize: Skipped %d soft-deleted book(s)", skippedDeleted)
	}
	if skippedMissingFiles > 0 {
		log.Info("Organize: Skipped %d book(s) with missing book files", skippedMissingFiles)
	}
	if skippedVersionGroupUnreadable > 0 {
		log.Warn("Organize: Held back %d non-primary book(s) whose version group could not be read", skippedVersionGroupUnreadable)
	}
	return booksToOrganize, alreadyCorrect, filterHeldBack{
		placeholderTitle:       skippedPlaceholderTitle,
		versionGroupUnreadable: skippedVersionGroupUnreadable,
		unreadableAudio:        skippedUnreadableAudio,
		alreadyPlaced:          skippedAlreadyPlaced,
		copyInTrash:            skippedCopyInTrash,
		needsMetadata:          skippedNeedsMetadata,
		rootDir:                rootDir,
	}
}

// maxAudioGateProbesPerRun bounds how many never-probed book_file rows one
// organize run probes inside the audio gate. Each probe is itself bounded
// (bookfileaudio.ProbeTimeout) and its result is stored, so a run that hits the
// cap holds the rest back and the next run continues where it stopped. In
// steady state there are none to probe: the scan measures a row when it creates
// it, so only rows whose probe could not run are ever left unprobed.
//
// It counts probes that RAN. One that could not (no mediainfo or ffprobe, a dead
// mount, a non-audio extension) is given back (audioGate.refundProbe): such rows
// are the ones left unprobed run after run, in the same order, so charging them
// would let the first hundred starve every later row for ever. Under concurrency
// a book can read the budget as spent in the instant before such a refund lands;
// it is held for this run and probed on the next, like any book past the cap.
const maxAudioGateProbesPerRun = 100

// bookIsInLibrary reports whether the book's file_path is already under rootDir,
// the books the filter re-organizes in place instead of copying in.
func bookIsInLibrary(book *database.Book, rootDir string) bool {
	return rootDir != "" && pathutil.IsWithin(book.FilePath, rootDir)
}

// heldSampleSize bounds how many held books the filter's warn line names.
const heldSampleSize = 5

// audioGate decides Request.RequireReadableAudio for one organize run; it holds
// the run's probe budget. The budget is spent from several workers
// (audioGate.evaluate), so it is behind mu.
type audioGate struct {
	svc        *Service
	mu         sync.Mutex
	probesLeft int
	// held are the review records as the run began (wasHeld).
	heldOnce sync.Once
	held     map[string]database.HeldImport
}

// runRecheck carries what the per-book step of an organize run needs to apply
// the audio gate to a book the filter did not gate. The filter gates only books
// outside the library (a book inside it is renamed in place, no bytes copied),
// but a book is re-read under its scan lock just before it is organized, and a
// scan can have moved its file_path out of the library in between. Organized as
// it is now it would be COPIED in, unchecked: exactly what the gate exists to
// stop. rootDir is the root the filter used.
//
// confirmed asks again whether the book's details are confirmed
// (Request.RequireConfirmedMetadata): a match can be undone in between.
type runRecheck struct {
	rootDir   string
	audio     bool
	confirmed bool
}

// heldReason says why book is held back by the audio gate, or "" when it may be
// organized. The decision comes from the PRESENT book_file rows' recorded
// duration state (database.BookFile.DurationState), never from Book.Duration
// alone, which is nil for books a scan wrote before the rows were measured and
// could carry a fileSize / bitrate estimate:
//
//   - a row at the attempt ceiling for a reason other than a timeout
//     (Unreadable) holds the book: a settled file fault is on record;
//   - a row with a recorded probe failure that has attempts left (ProbeFailed),
//     or whose ceiling was reached through timeouts, is measured again, at most
//     once per audioRetryMinInterval per row and within the run's probe budget:
//     a failure on record is evidence, not a verdict, and nothing else retries
//     it (the scan skips an unchanged file and the backfill is manual), so a
//     single transient fault held a book until its bytes changed. A measurement
//     that fails again is one more attempt toward the ceiling; one that
//     succeeds releases the row. While the retry is not due, or the budget is
//     spent, the failure on record holds the book;
//   - a row never probed (Unprobed) is probed once through
//     bookfileaudio.EnsureDuration, bounded, and the row is stored; the new
//     state then decides. A probe that could not run (no ffprobe, a dead mount)
//     leaves the row unprobed, which is unknown, not a fault;
//   - with no fault on record the book passes when any row has a measured
//     duration, or, failing that, when Book.Duration is positive; otherwise it
//     is held as having no duration at all.
//
// Before any of that, a file with part of its audio missing holds the book
// (checkNoGaps): its header still gives a full duration, so the rows would
// pass it.
//
// A store error reading the rows is not held against the book (the duration
// alone decides): the organize filter already has its own handling for an
// unreadable book_file list, and this gate must not turn a transient read error
// into a second reason to refuse.
func (g *audioGate) heldReason(book *database.Book, log logger.Logger) string {
	files, err := g.svc.db.GetBookFiles(book.ID)
	if err != nil {
		log.Debug("Organize: audio gate could not read book_files of %s: %v", book.ID, err)
		return durationOnlyReason(book)
	}
	if err := checkNoGaps(book, files); err != nil {
		return err.Error()
	}
	measured := 0
	for i := range files {
		f := &files[i]
		if f.Missing || f.FilePath == "" {
			continue
		}
		state := f.DurationState()
		// A failure on record is re-measured only when the gap since this
		// process last did so has passed. claim checks that and reserves the
		// row in one step, so two runs inside the gate at once (the post-scan
		// hook and the scheduled organize) cannot both measure it.
		retry := needsRetry(state, f.Scan.DurationOK.LastError) && g.svc.audioRetries.claim(f.ID)
		if state == database.DurationUnprobed || retry {
			if !g.takeProbe() {
				if retry {
					g.svc.audioRetries.release(f.ID)
				}
				if state == database.DurationUnprobed {
					return "the audio gate's probe budget for this run is spent; the file is probed on the next run"
				}
				return "a book file's audio failed to probe (" + state.String() + "); the gate's probe budget for this run is spent, so the retry waits for the next run"
			}
			src := bookfileaudio.EnsureDuration(f, bookfileaudio.Known{}, log)
			switch src {
			case bookfileaudio.SourceProbe, bookfileaudio.SourceProbeFailed:
				// A real attempt on the file: it keeps its place in the budget,
				// and a retry keeps its claim, which is what uses up the row's gap.
				if uerr := g.svc.db.UpdateBookFile(f.ID, f); uerr != nil {
					log.Warn("Organize: audio gate probed %s but could not store the result: %v", logger.SanitizeLogValue(f.FilePath), uerr)
				}
			default:
				// The probe could not run (no mediainfo or ffprobe, a dead
				// mount, an extension that is not audio) or there was nothing to
				// probe: it measured nothing, recorded no attempt and left the
				// row as it was. Charging it to the budget would let the first
				// maxAudioGateProbesPerRun such rows, which sit in the same order
				// on every run, use the whole budget and starve every later row
				// for ever. So it is given back, and the retry gap is left
				// unspent for the same reason (the claim is released).
				g.refundProbe()
				if retry {
					g.svc.audioRetries.release(f.ID)
				}
			}
			state = f.DurationState()
		}
		switch state {
		case database.DurationKnown:
			measured++
		case database.DurationProbeFailed, database.DurationUnreadable:
			return "a book file's audio failed to probe (" + state.String() + ")"
		}
	}
	if measured > 0 {
		return ""
	}
	return durationOnlyReason(book)
}

// checkNoGaps returns an error wrapping fileops.ErrAudioGap when a present file
// of book has part of its audio missing, which is what a download that never
// finished leaves. A file that cannot be checked is for the copy to report.
func checkNoGaps(book *database.Book, files []database.BookFile) error {
	paths := make([]string, 0, len(files)+1)
	for i := range files {
		if !files[i].Missing && files[i].FilePath != "" {
			paths = append(paths, files[i].FilePath)
		}
	}
	if len(paths) == 0 {
		paths = append(paths, book.FilePath)
	}
	for _, p := range paths {
		if err := fileops.CheckNoGap(p); errors.Is(err, fileops.ErrAudioGap) {
			return err
		}
	}
	return nil
}

// durationOnlyReason holds a book whose Book.Duration is nil or 0.
func durationOnlyReason(book *database.Book) string {
	if book.Duration == nil || *book.Duration <= 0 {
		return "no duration is known"
	}
	return ""
}

// bookNeedsReOrganize checks whether a book already in RootDir needs to be
// moved because its current path doesn't match the target path derived from
// current metadata.
func (orgSvc *Service) bookNeedsReOrganize(book *database.Book, log logger.Logger) (bool, error) {
	org := orgSvc.newOrganizer()

	// Determine dir vs file by extension — avoids os.Stat (the main scan bottleneck)
	// Follows supported_extensions. Getting this wrong is not cosmetic: a book
	// whose extension was missing from the private list took the directory
	// branch and was compared against GenerateTargetDirPath, so it was judged
	// to need a re-organize on every pass, forever.
	isFile := config.SupportedExtensionSet().MatchPath(book.FilePath)

	if !isFile {
		targetDir, err := org.GenerateTargetDirPath(book)
		if err != nil {
			return false, err
		}
		return book.FilePath != targetDir, nil
	}

	targetPath, err := org.GenerateTargetPath(book)
	if err != nil {
		return false, err
	}
	return book.FilePath != targetPath, nil
}

// ReOrganizeInPlace renames/moves a book that is already in RootDir to its
// correct location based on current metadata. Returns the new path. It
// records nothing: a caller running under an operation uses
// ReOrganizeInPlaceRecorded so the move can be undone.
func (orgSvc *Service) ReOrganizeInPlace(book *database.Book, log logger.Logger) (string, error) {
	path, _, err := orgSvc.reOrganizeInPlace(book, log)
	return path, err
}

// reOrganizeInPlace is ReOrganizeInPlace plus the destination-conflict
// resolution it applied (nil when the target was free), which OrganizeOneBook
// carries out on the Landing.
func (orgSvc *Service) reOrganizeInPlace(book *database.Book, log logger.Logger) (string, *InPlaceResolution, error) {
	org := orgSvc.newOrganizer()
	if !org.HasResolvedAuthor(book) {
		return "", nil, ErrAuthorUnresolved
	}
	oldPath := book.FilePath
	var res *InPlaceResolution

	info, err := os.Stat(oldPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, fmt.Errorf("source path no longer exists: %s — re-scan the library to update tracking", oldPath)
		}
		if os.IsPermission(err) {
			return "", nil, fmt.Errorf("permission denied reading source: %s — check filesystem permissions and ACLs", oldPath)
		}
		return "", nil, fmt.Errorf("cannot access source %s: %w", oldPath, err)
	}

	// A multi-file book whose path is ONE of its files moves as a whole:
	// renaming its path would move one chapter and strand the rest.
	if present, ok, mfErr := orgSvc.multiFileInPlaceRows(book, info); mfErr != nil {
		return "", nil, mfErr
	} else if ok {
		path, _, err := orgSvc.reOrganizeMultiFileInPlace(book, present, log)
		return path, nil, err
	}

	var targetPath string
	if info.IsDir() {
		targetPath, err = org.GenerateTargetDirPath(book)
	} else {
		targetPath, err = org.GenerateTargetPath(book)
	}
	if err != nil {
		return "", nil, err
	}

	if oldPath == targetPath {
		orgSvc.stampInPlace(book, log)
		return targetPath, res, nil
	}

	// Refusals that depend only on the source: the frozen iTunes tree, a file
	// another book's book_file row owns, and a multi-file book whose path is
	// one of its files. See refuseUnsafeInPlaceMove.
	if err := orgSvc.refuseUnsafeInPlaceMove(book, oldPath, info, targetPath); err != nil {
		return "", nil, err
	}

	// A file in a one-chapter-per-folder layout is declined from its SOURCE
	// path, whether or not the target is free and before any collision logic,
	// so the answer is the same whatever batch its siblings arrive in. See
	// declineChapterFolder.
	if err := orgSvc.declineChapterFolder(book, oldPath, info, targetPath); err != nil {
		return "", nil, err
	}

	// A file the book's records do not name is not moved: nothing would point
	// at it afterwards. driftedRow is the one record that may follow it.
	driftedRow, err := orgSvc.rowForInPlaceFile(book, oldPath, info, targetPath)
	if err != nil {
		return "", nil, err
	}

	// Create parent directory for target
	parentDir := filepath.Dir(targetPath)
	if err := os.MkdirAll(parentDir, 0775); err != nil {
		return "", nil, fmt.Errorf("cannot create target directory %s: %w (check parent permissions and disk space)", parentDir, err)
	}

	// An occupied destination is resolved, not refused: adopt the book as a
	// version of the occupant's book when it holds the same audio, move to a
	// _copyN name when it is a different file, or decline with a durable skip.
	// See inplace_collision.go. The decision and everything after it run under
	// a per-destination-directory lock (lockInPlaceDestination) so two workers
	// cannot both pick one _copyN name or both adopt against a stale group.
	unlock := lockInPlaceDestination(targetPath)
	defer unlock()
	if dstLink, lerr := os.Lstat(targetPath); lerr == nil && !(info.IsDir() && dstLink.IsDir() && dirIsEmpty(targetPath)) {
		// A pair declined on an earlier run stays declined until the source or
		// the occupant changes size or mtime, or the book targets elsewhere.
		// The database evidence the decision read is compared too, so a
		// fingerprint backfill re-opens a same_audio_unverified pair.
		evidence := func() string { return orgSvc.skipEvidence(book, oldPath, targetPath, info.Size(), dstLink.Size()) }
		if OrganizeCollisionBlocked(orgSvc.db, book.ID, targetPath, oldPath, evidence) {
			return "", nil, &DestinationConflictError{Category: OutcomeSkippedDurable, Source: oldPath, Target: targetPath,
				Reason: "declined on an earlier run; retried once the source or the occupant changes"}
		}
		r, rerr := orgSvc.resolveOccupiedInPlace(book, oldPath, targetPath, info, dstLink, log)
		if rerr != nil {
			return "", nil, rerr
		}
		res = r
		if r.adopted() {
			log.Debug("Organize: %s kept in place as a version of book %s (%s at %s)", oldPath, r.OccupantBookID, r.Outcome, targetPath)
			return oldPath, res, nil
		}
		if r.FinalTarget == oldPath {
			// Already beside the occupant under a _copyN name: nothing moves.
			orgSvc.stampInPlace(book, log)
			return oldPath, nil, nil
		}
		log.Debug("Organize: %s is occupied by a different file; moving to %s", targetPath, r.FinalTarget)
		targetPath = r.FinalTarget
	}

	// Move the file or directory. moveExclusive cannot overwrite an existing
	// destination: for a file it link(2)s then unlinks, and link fails EEXIST
	// even against a worker that landed there a microsecond ago; for a
	// directory it relies on rename(2) refusing a non-empty occupant. The
	// safeRename this replaced checked-then-renamed, and two workers moving
	// different books into one target both passed the check — rename(2) then
	// silently REPLACED, destroying whichever book got there first.
	if err := placeRecreatingDir(oldPath, targetPath, func() error {
		return moveExclusive(oldPath, targetPath)
	}); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", nil, fmt.Errorf("cannot move %s -> %s: destination already exists — refusing to overwrite; resolve the collision first", oldPath, targetPath)
		}
		return "", nil, fmt.Errorf("cannot move %s -> %s: %w (verify both paths exist, target not in use, same filesystem, write permission)", oldPath, targetPath, err)
	}

	// Point the book record at the new path. Written via modifyBook
	// (column-scoped, under the book lock), not the in-memory `book` pointer
	// directly — see that helper's doc comment. The "organized" stamp waits
	// until the file rows below name the new path too: markOrganized reads
	// them to decide whether Audiobookshelf can list the book.
	book.FilePath = targetPath
	if err := orgSvc.modifyBook(book.ID, func(b *database.Book) error {
		b.FilePath = targetPath
		return nil
	}); err != nil {
		log.Warn("Failed to update book path for %s: %s", book.ID, err.Error())
	}

	// Keep the book_files rows in step with the move — for a single-file book
	// as well as a directory book.
	//
	// 🔴 Until 2026-09-05 this ran ONLY under `if info.IsDir()`, so a
	// single-file book's row kept pointing at the pre-move path after the file
	// moved. The download/stream endpoint (abs.serveItemFile) resolves the
	// bytes THROUGH the book_file row, not through book.FilePath, so every
	// single-file book that an apply renamed answered 404 ("bytes_missing")
	// for download and playback while its book record looked correct. The
	// stale row also made the next scan mint a DUPLICATE book at the new path,
	// because GetBookByFilePath(newPath) found nothing. Both symptoms trace to
	// this one row not being rewritten.
	//
	// A row-update failure is not fatal here: the physical move already
	// succeeded, so MarkNeedsRescan (once, after the loop) lets the next scan
	// self-heal the pointer rather than leaving the file silently unplayable.
	// Mirrors the MarkNeedsRescan idiom used elsewhere in this file (see
	// CreateOrganizedVersion).
	if bookFiles, bfErr := orgSvc.db.GetBookFiles(book.ID); bfErr == nil {
		var rescanNeeded bool
		var matchedAny bool
		for _, bf := range bookFiles {
			var newFilePath string
			switch {
			case !info.IsDir() && bf.FilePath == oldPath:
				// Single-file book: the row names the file that just moved.
				newFilePath = targetPath
			case driftedRow != "" && bf.ID == driftedRow:
				// The row's own path was gone and this is the book's one file.
				newFilePath = targetPath
				bf.Missing = false
			case info.IsDir() && strings.HasPrefix(bf.FilePath, oldPath+string(os.PathSeparator)):
				// Directory book: rebase each track under the new directory.
				// The trailing separator in the prefix keeps a sibling whose
				// path merely starts with oldPath ("…/Book 2" vs "…/Book 20")
				// from being rewritten.
				newFilePath = filepath.Join(targetPath, strings.TrimPrefix(bf.FilePath, oldPath+string(os.PathSeparator)))
			default:
				continue
			}
			matchedAny = true
			bf.FilePath = newFilePath
			bf.ITunesPath = orgSvc.ComputeITunesPath(newFilePath)
			if err := orgSvc.db.UpdateBookFile(bf.ID, &bf); err != nil {
				log.Warn("ReOrganizeInPlace: failed to update book_file %s path for book %s: %s", bf.ID, book.ID, err.Error())
				rescanNeeded = true
			}
		}
		// rowForInPlaceFile refused a file no row names before it moved, so this
		// is a row that changed while the file moved: flag it for the next scan
		// rather than returning a silent success. (A
		// directory book with no matching row is left alone: its tracks may live
		// outside oldPath by design, and MarkNeedsRescan on every such book would
		// be noise.)
		if len(bookFiles) > 0 && !matchedAny && !info.IsDir() {
			log.Warn("ReOrganizeInPlace: single-file book %s moved but no book_file row matched the old path; marking for rescan", book.ID)
			rescanNeeded = true
		}
		if rescanNeeded {
			_ = orgSvc.db.MarkNeedsRescan(book.ID)
		}
	} else {
		// The move already succeeded, but we could not even read the rows to
		// rewrite them, so every one now points at the old (moved-away) path.
		// Mark for rescan so it self-heals.
		log.Warn("ReOrganizeInPlace: failed to load book_files for %s after move, marking for rescan: %s", book.ID, bfErr.Error())
		_ = orgSvc.db.MarkNeedsRescan(book.ID)
	}
	orgSvc.stampInPlace(book, log)

	// Try to remove the now-empty parent directory tree
	orgSvc.cleanupEmptyParents(filepath.Dir(oldPath), libroot.Dir(), log)

	log.Info("Re-organized: %s → %s", oldPath, targetPath)
	return targetPath, res, nil
}

// stampInPlace marks a book that is where it belongs as organized, on the
// stored row (markOrganized) and on the in-memory book.
func (orgSvc *Service) stampInPlace(book *database.Book, log logger.Logger) {
	organizedState := "organized"
	now := time.Now()
	stamp := func(b *database.Book) {
		b.LibraryState = &organizedState
		b.LastOrganizedAt = &now
	}
	stamp(book)
	group, err := orgSvc.markOrganized(book.ID, stamp)
	if err != nil {
		log.Warn("Organize: failed to mark book %s as organized: %s", book.ID, err.Error())
	}
	orgSvc.settlePrimary(group, log)
}

// markOrganized writes stamp, which makes the stored row of an existing book
// "organized", through modifyBook. It is the one way this package does that.
//
// The write makes the book visible in Audiobookshelf, so a merge redirect that
// a restore from the trash left on its item goes with it (merge.MakeListed);
// otherwise the item keeps opening the surviving book (issue #5948). The
// decision reads the book's file rows, so a caller that moved files updates
// those first. stamp also runs on a copy of the row and must only set columns.
//
// LOCKS. MakeListed takes the merge lock when the book has a redirect. Callers
// may hold the book (internal/booklock), its file-work or path key and an
// in-place destination lock: nothing takes one of those while it holds the
// merge lock. They must not hold a version-group lock (versionprimary), which
// merges take under the merge lock.
//
// group is the book's version group when this write is what made the book
// "organized", and "" otherwise. The caller passes it to settlePrimary: until
// then nothing in the group may have been fit to be its primary, and a book is
// listed only through one (issue #6105).
func (orgSvc *Service) markOrganized(bookID string, stamp func(*database.Book)) (group string, err error) {
	err = merge.MakeListed(orgSvc.db, bookID, stamp, func() (bool, error) {
		err := orgSvc.modifyBook(bookID, func(b *database.Book) error {
			group = ""
			if b.VersionGroupID != nil && !libraryStateIs(b, "organized") {
				group = *b.VersionGroupID
			}
			stamp(b)
			return nil
		})
		return err == nil, err
	})
	if err != nil {
		return "", err
	}
	return group, nil
}

func libraryStateIs(b *database.Book, state string) bool {
	return b.LibraryState != nil && *b.LibraryState == state
}

// settlePrimary leaves version group gid with exactly one live, eligible
// primary. A healthy group (its incumbent is organized with its files present
// under the library root) keeps it; a group whose incumbent is not gets the
// best eligible member. No ffprobe on this path: chapter counts come from the
// chapter table. A failure is logged, not returned: the organize itself has
// committed. The caller must not hold a version-group lock. An empty gid is a
// no-op.
func (orgSvc *Service) settlePrimary(gid string, log logger.Logger) {
	if gid == "" {
		return
	}
	res, err := versionprimary.EnsureSinglePrimary(context.Background(), orgSvc.db, gid,
		versionprimary.Env{RootDir: libroot.Dir()})
	switch {
	case err != nil:
		log.Warn("organize: primary hand-off for version group %s failed: %v", gid, err)
	case res.Outcome == versionprimary.OutcomeHeld:
		log.Info("organize: version group %s has no copy fit to be its primary (%s)", gid, res.Decision.HoldReason)
	case len(res.Writes) > 0:
		log.Info("organize: version group %s primary is %s (%s)", gid, res.PrimaryID, res.Outcome)
	}
}

// cleanupEmptyParents removes empty directories from dir up to (but not
// including) stopAt. The walk only runs while dir is strictly inside stopAt on
// a path-separator boundary: a bare HasPrefix let a dir under a sibling such
// as "/lib2" (stopAt "/lib") be walked and its empty parents removed. An empty
// stopAt removes nothing.
func (orgSvc *Service) cleanupEmptyParents(dir, stopAt string, log logger.Logger) {
	for dir != stopAt && pathutil.IsWithin(dir, stopAt) && dir != "/" {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) > 0 {
			break
		}
		if err := os.Remove(dir); err != nil {
			log.Debug("Could not remove empty dir %s: %s", dir, err.Error())
			break
		}
		log.Debug("Removed empty directory: %s", dir)
		dir = filepath.Dir(dir)
	}
}

// modifyBook writes the columns mutate sets onto the stored book row through
// store.ModifyBook. Until 2026-09-14 this was hydrateAndUpdateBook: a
// GetBookByID -> mutate -> UpdateBook round trip whose "hydrate" step existed
// so an organizer writeback never wrote a BookCore-derived (.ToBook()) copy
// and wiped the heavy fields (Description, BookSigV1, etc.) under a
// full-fidelity backend. That read-then-whole-row write still lost updates:
// a column another writer committed between the read and the write (a
// metadata apply's Duration, a scan's file counts) was reverted by it.
//
// ModifyBook reads the row under the book's write lock and writes what mutate
// changed, so "hydrate" now means: mutate is handed the stored row as it is at
// write time and sets ONLY the columns its site owns. It must never copy
// fields from a page-derived in-memory Book onto b, and may return
// database.ErrSkipBookWrite to write nothing.
//
// Fail-closed is unchanged: a store error, or a book deleted mid-organize
// ((nil, nil) from ModifyBook), skips the write and returns an error rather
// than falling back to writing the possibly-Core-derived in-memory copy — the
// one shape of write this helper exists to prevent.
func (orgSvc *Service) modifyBook(bookID string, mutate func(*database.Book) error) error {
	updated, err := orgSvc.db.ModifyBook(bookID, mutate)
	if err != nil {
		return err
	}
	if updated == nil {
		return fmt.Errorf("book %s not found for organizer write", bookID)
	}
	return nil
}

// stampOrganizeMetadata writes the LibraryState/LastOrganizeOperationID/
// LastOrganizedAt stamp onto the stored book row through markOrganized, which
// sets only those columns. See modifyBook for the rationale.
//
// LibraryState MUST be set here, not just the two timestamps. All three callers
// mean "this book is now sitting at its correct organized path": the
// oldPath==newPath branch, the alreadyInRoot re-organize branch, and the bulk
// alreadyCorrect stamp. Until 2026-08-11 this helper wrote only the two stamp
// fields, so a book that was PERFECTLY organized kept library_state="imported"
// forever — and the dashboard's "Needs Organizing" card counts exactly
// library_state=="imported". Re-running organize could never clear it, because
// FilterBooksNeedingOrganization diverts already-correct books into
// alreadyCorrect BEFORE they can reach ReOrganizeInPlace, which does set the
// state correctly (see the oldPath==targetPath branch). That asymmetry — one
// path marking the state, its sibling silently not — is what produced a
// permanent, self-refilling organize backlog.
//
// An EMPTY operationID is a normal, expected call: post-scan auto-organize
// (server.go) organizes with no operation behind it. It means "no operation to
// attribute this to", NOT "attribute this to the empty operation" — so the
// previous operation id is left in place rather than blanked. Writing &"" here
// erased the record of which run last organized a book every time the automatic
// path touched it, which is the one path that runs unattended and most often.
// LibraryState and LastOrganizedAt are facts about the BOOK and are always
// written; only the audit attribution is conditional.
//
// It returns the version group to settle, as markOrganized does.
func (orgSvc *Service) stampOrganizeMetadata(bookID, operationID string, when time.Time) (group string, err error) {
	organizedState := "organized"
	return orgSvc.markOrganized(bookID, func(b *database.Book) {
		b.LibraryState = &organizedState
		if operationID != "" {
			b.LastOrganizeOperationID = &operationID
		}
		b.LastOrganizedAt = &when
	})
}

// stampAlreadyCorrectWorkers bounds the bulk stamp. It matches organizeBooksHeld'
// own numWorkers: the work is one Pebble read plus one write per book, and both
// loops hit the same store.
const stampAlreadyCorrectWorkers = 8

// stampAlreadyCorrect records that every book already sitting at its correct
// organized path IS organized, and returns how many were processed.
//
// It is a method rather than an inline loop for two reasons: the gate it used to
// carry was a real bug that nothing could have caught (see below), and a
// library-scale loop doing a DB read+write per item is exactly the shape
// CLAUDE.md's concurrency mandate names. It runs on a bounded pool for that
// reason — the books are disjoint (one row each, keyed by distinct book id), so
// parallel workers can never touch the same row. With lockBooks each stamp is
// written under that book's lock (internal/booklock), taken and released
// around the one write.
//
// NOT GATED ON operationID, and that is the fix, not an oversight. Being at the
// correct organized path is a fact about the BOOK; having an operation to
// attribute it to is a separate question, and stampOrganizeMetadata already
// keeps the attribution conditional. CommitLanding's three branches have always
// drawn the line there — they stamp unconditionally and gate only their
// CreateOperationChange rows — and this loop was the ONE place that gated the
// stamp itself.
//
// That asymmetry is what kept the library_state revert alive even after the
// scanner stopped causing it (scanner/override_guard.go). Post-scan
// auto-organize passes an EMPTY operation id, so the books a rescan had just
// reverted to "imported" were diverted into alreadyCorrect — they ARE at their
// correct paths — and then never re-stamped. The ABS layer serves only
// library_state == "organized", so they stayed invisible with nothing left in
// the system able to put them back.
//
// Cancellation is honoured but a stamp is never rolled back: each write is
// independently true, so a cancelled run leaves fewer books stamped rather than
// an inconsistent set. With lockBooks a book another run holds past
// organizeBookLockWait is not stamped (the next organize stamps it), so the
// stamp never waits on one book indefinitely.
func (orgSvc *Service) stampAlreadyCorrect(ctx context.Context, alreadyCorrect []database.Book, operationID string, log logger.Logger, lockBooks bool) int {
	if len(alreadyCorrect) == 0 {
		return 0
	}
	stampNow := time.Now()
	var stamped atomic.Int64
	var groupsMu sync.Mutex
	groups := map[string]bool{} // version groups with a newly organized book

	// With lockBooks the stamp runs like organizeBooksHeld's two passes: the
	// first tries each book's lock and sets a busy one aside, the second
	// waits for those under one shared deadline (organizeBookLockWait), so a
	// book another run holds can delay the stamp by that bound at most, never
	// indefinitely; one still held then is left for the next organize.
	var busyMu sync.Mutex
	var busy []int
	var stillBusy atomic.Int64
	runPass := func(indices []int, waitCtx context.Context) {
		jobs := make(chan int, stampAlreadyCorrectWorkers*2)
		var wg sync.WaitGroup
		for range stampAlreadyCorrectWorkers {
			wg.Go(func() {
				for i := range jobs {
					b := &alreadyCorrect[i]
					release := func() {}
					if lockBooks {
						// The stamp writes this book's row only.
						var r func()
						var lerr error
						if waitCtx == nil {
							var ok bool
							r, ok, lerr = booklock.TryHold(ctx, b.ID)
							if lerr == nil && !ok {
								busyMu.Lock()
								busy = append(busy, i)
								busyMu.Unlock()
								continue
							}
						} else {
							r, lerr = holdNowOrWait(ctx, waitCtx, []string{b.ID})
							if lerr != nil && ctx.Err() == nil && waitCtx.Err() != nil {
								stillBusy.Add(1)
								continue
							}
						}
						if lerr != nil {
							log.Debug("Organize: already-correct book %s not locked, not stamped: %s", b.ID, lerr.Error())
							continue
						}
						release = r
					}
					group, updateErr := orgSvc.stampOrganizeMetadata(b.ID, operationID, stampNow)
					release()
					if updateErr != nil {
						log.Debug("Organize: failed to stamp already-correct book %s: %s", b.ID, updateErr.Error())
						continue
					}
					stamped.Add(1)
					if group != "" {
						groupsMu.Lock()
						groups[group] = true
						groupsMu.Unlock()
					}
				}
			})
		}
		for _, i := range indices {
			if ctx.Err() != nil || log.IsCanceled() {
				break
			}
			jobs <- i
		}
		close(jobs)
		wg.Wait()
	}
	all := make([]int, len(alreadyCorrect))
	for i := range all {
		all[i] = i
	}
	runPass(all, nil)
	if len(busy) > 0 && ctx.Err() == nil && !log.IsCanceled() {
		deferred := busy
		busy = nil
		waitCtx, cancel := context.WithTimeout(ctx, organizeBookLockWait)
		runPass(deferred, waitCtx)
		cancel()
		if n := stillBusy.Load(); n > 0 {
			log.Info("Organize: %d already-correct book(s) were held by another job past the lock wait and were not stamped; the next organize stamps them", n)
		}
	}

	// After every stamp, so a group with two newly organized books gets the
	// better one, and once per group: the workers never share a row.
	sem := make(chan struct{}, stampAlreadyCorrectWorkers)
	var wg sync.WaitGroup
	for group := range groups {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			orgSvc.settlePrimary(group, log)
		})
	}
	wg.Wait()

	// The count reports stamps that actually landed. Returning len() regardless,
	// as the sequential version did, reported every book as already-correct even
	// when its write failed — the summary then disagreed with the database, and
	// the "Needs Organizing" backlog it was supposed to explain stayed full.
	return int(stamped.Load())
}

// LandingOutcome is what CommitLanding persisted for one organized book.
type LandingOutcome int

const (
	// LandingUnchanged: the landing is the book's current path. The book was
	// stamped as organized; no row changed its path.
	LandingUnchanged LandingOutcome = iota
	// LandingRenamed: an in-place landing. ReOrganizeInPlace already rewrote
	// the book's own rows; CommitLanding stamped it and recorded the rename.
	LandingRenamed
	// LandingVersioned: an out-of-root landing. CreateOrganizedVersion wrote
	// the version row and its book_file rows at the landed paths and demoted
	// the original.
	LandingVersioned
	// LandingAdopted: the destination held the same audio, so the book was
	// linked as a non-primary version of the occupant's book and left where it
	// was. CommitLanding recorded the change rows; nothing was stamped.
	LandingAdopted
)

// CommitLanding persists what OrganizeOneBook did for book: it takes the
// Landing that call returned and writes whatever the database needs to agree
// with the disk -- the organize stamp for an unchanged or in-place landing, or
// the organized version row (with its book_file rows) for a landing outside
// the library root. It records the OperationChange rows for operationID (none
// when it is empty) on every branch, including the failure of the version
// write, so an operation's summary and its change log cannot disagree.
//
// It is THE row-writing step after OrganizeOneBook, for every caller.
// organizeBooksHeld, the batch-save op and metafetch's library copy all go
// through it; until 2026-09-02 each had its own copy of this branch and three
// of the copies wrote no book_file rows at all -- files moved, rows still
// naming the source. A caller that needs to act on the outcome (a handler's
// response, an op's counters) switches on the returned LandingOutcome; the
// created version row is returned only for LandingVersioned.
//
// On a failed version write it returns the error WITHOUT having demoted the
// original: CreateOrganizedVersion has already removed the row and the files
// it wrote (Landing.Created), so the book is exactly as it was before the
// organize.
func (orgSvc *Service) CommitLanding(book *database.Book, landing *Landing, operationID string, log logger.Logger) (LandingOutcome, *database.Book, error) {
	if book == nil {
		return LandingUnchanged, nil, fmt.Errorf("organize: cannot commit a landing for a nil book")
	}
	if landing == nil || landing.Path == "" {
		return LandingUnchanged, nil, fmt.Errorf("organize: no landing for %s (%s) — nothing to commit", book.Title, book.ID)
	}
	// The path the book had BEFORE the organize. An in-place landing has
	// already moved the file and rewritten book.FilePath to the new path, so
	// reading book.FilePath here made every in-place move look like a no-op:
	// it was recorded as organize_skipped with old == new, counted as
	// already-correct, and undo -- which reads the organize_rename record --
	// could not see it. SourcePath carries the real old path.
	oldPath := book.FilePath
	if landing.SourcePath != "" {
		oldPath = landing.SourcePath
	}
	newPath := landing.Path
	now := time.Now()

	if landing.Resolution.adopted() {
		orgSvc.recordAdoptChanges(book, landing.Resolution, operationID)
		return LandingAdopted, nil, nil
	}

	if oldPath == newPath {
		group, updateErr := orgSvc.stampOrganizeMetadata(book.ID, operationID, now)
		if updateErr != nil {
			log.Debug("Organize: failed to stamp book %s: %s", book.ID, updateErr.Error())
		}
		orgSvc.settlePrimary(group, log)
		if operationID != "" {
			orgSvc.recordChange(&database.OperationChange{
				ID:          ulid.Make().String(),
				OperationID: operationID,
				BookID:      book.ID,
				ChangeType:  "organize_skipped",
				FieldName:   "file_path",
				OldValue:    oldPath,
				NewValue:    oldPath,
			})
		}
		return LandingUnchanged, nil, nil
	}

	if landing.InPlace {
		group, updateErr := orgSvc.stampOrganizeMetadata(book.ID, operationID, now)
		if updateErr != nil {
			log.Debug("Organize: failed to stamp re-organized book %s: %s", book.ID, updateErr.Error())
		}
		orgSvc.settlePrimary(group, log)
		log.Info("Re-organized %s: %s → %s", book.Title, oldPath, newPath)
		if operationID != "" {
			if recErr := RecordInPlaceMove(orgSvc.db, book.ID, landing, oldPath, operationID); recErr != nil {
				log.Warn("Organize: %s", recErr.Error())
			}
		}
		if operationID != "" {
			oldState := ""
			if book.LibraryState != nil {
				oldState = *book.LibraryState
			}
			if landing.SourcePath != "" {
				// The in-memory book was already stamped "organized" by the
				// move; the landing carries what it was before.
				oldState = landing.SourceLibraryState
			}
			orgSvc.recordChange(&database.OperationChange{
				ID:          ulid.Make().String(),
				OperationID: operationID,
				BookID:      book.ID,
				ChangeType:  "metadata_update",
				FieldName:   "library_state",
				OldValue:    oldState,
				NewValue:    "organized",
			})
		}
		return LandingRenamed, nil, nil
	}

	// Version-aware organize: create a new book record for the organized copy.
	createdBook, createErr := orgSvc.CreateOrganizedVersion(book, landing, operationID, log)
	if createErr != nil {
		// Record the failure against the operation, the same way the
		// file-operation failure path in organizeBooksHeld does. This used to be
		// skipped: the op's summary said N failed and the change log held
		// fewer than N organize_failed rows, and the gap looked like clean
		// books rather than unrecorded failures.
		if operationID != "" {
			orgSvc.recordChange(&database.OperationChange{
				ID:          ulid.Make().String(),
				OperationID: operationID,
				BookID:      book.ID,
				ChangeType:  "organize_failed",
				FieldName:   "file_path",
				OldValue:    oldPath,
				NewValue:    createErr.Error(),
			})
		}
		return LandingUnchanged, nil, createErr
	}

	// Stamp the new organized book record with this operation. This stays a
	// whole-row UpdateBook on purpose: it is the first write of a row CreateBook
	// returned moments ago, not a read-modify-write of a shared row, so there is
	// no concurrent writer's column for a whole-row write to revert.
	createdBook.LastOrganizeOperationID = &operationID
	createdBook.LastOrganizedAt = &now
	if _, updateErr := orgSvc.db.UpdateBook(createdBook.ID, createdBook); updateErr != nil {
		log.Debug("Organize: failed to stamp new book %s: %s", createdBook.ID, updateErr.Error())
	}

	log.Info("Organized %s: created version %s → %s (original kept at %s)",
		book.Title, createdBook.ID, newPath, oldPath)
	return LandingVersioned, createdBook, nil
}

// organizeBookLockWait bounds, in total, the second pass's wait for books a
// library scan was reading on the first pass (lockBooks only). A var so tests
// can shorten it.
var organizeBookLockWait = 90 * time.Second

// OutcomeScanBusy counts books a library scan held for longer than
// organizeBookLockWait: skipped, not failed, so the next organize picks them up.
const OutcomeScanBusy = "scan_busy"

// sameIntPtr reports whether a and b are both nil or point at equal values.
func sameIntPtr(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// organizeBooksHeld organizes the given books. With lockBooks it takes each book's lock (below).
//
// With lockBooks each book is organized under its lock (internal/booklock:
// the core ref of the book and its library copy, then their scan locks), in
// two passes like batch-apply-candidates: pass 1 only TRIES each lock, so a
// book the scan or another job is holding is set aside instead of parking a
// worker and every other book organizes at full speed; pass 2 waits for the
// set-aside books under ONE shared organizeBookLockWait deadline, and a book
// still held then is counted Skipped under OutcomeScanBusy. The scan lock is
// L0, the outermost in the process (internal/scanlock): it is taken before
// OrganizeOneBook and CommitLanding take the version-group key (L1), and
// released after both. The already-correct stamp locks each book the same
// way (stampAlreadyCorrect).
//
// scope, when non-nil, is the run's folder scope. booksToOrganize was scoped
// when it was listed, but each book is organized as it is NOW (re-read under
// its scan lock with lockBooks, and OrganizeOneBook re-reads its rows either
// way), and a scan can have merged an outside file into it or repointed its
// file_path in between. So the same rule (folderScope.admit) is applied again
// to the row about to be organized, and a book that no longer passes is
// skipped and counted under its held-back outcome.
//
// held (outcome -> count, nil for none) is what the run's filter held back: it is
// carried on the returned Stats and reported in the run's summary line and
// organize_summary row, which are written before this returns and so cannot be
// amended by the caller afterwards.
//
// recheck, when non-nil, is the second look of the audio gate and of the gate on
// confirmed details at a book that changed after the filter judged it (see
// runRecheck). nil for a run without them.
func (orgSvc *Service) organizeBooksHeld(ctx context.Context, booksToOrganize []database.Book, alreadyCorrect []database.Book, log logger.Logger, operationID string, lockBooks bool, scope *folderScope, held map[string]int, recheck *runRecheck) *Stats {
	stats := &Stats{Total: len(booksToOrganize) + len(alreadyCorrect)}
	if len(held) > 0 {
		stats.Held = held
	}

	// Thread-safe counters and collectors
	var statsMu sync.Mutex
	var progressCounter atomic.Int64

	// pathMu/claimedPaths back a run-scoped, detection-only check for two
	// different books computing the SAME target path in one organizeBooksHeld
	// call (DEC-11). Purely observational — it never changes which path a
	// book organizes to; the fix (deduping the collision) is deferred. See
	// docs/plans/DECISIONS-PENDING.md row 11.
	var pathMu sync.Mutex
	claimedPaths := make(map[string]string, len(booksToOrganize))

	// Fragment collapse is decided for the whole batch BEFORE any worker moves
	// a file, so the outcome does not depend on which worker reaches a shared
	// target first. See detectFragmentCollapse.
	fragmentCollapsed := orgSvc.detectFragmentCollapse(ctx, booksToOrganize)

	const numWorkers = 8

	// The re-check's own probe budget: the filter's gate is local to the filter,
	// and a re-check is rare (a book moved out of the library mid-run).
	var recheckGate *audioGate
	if recheck != nil && recheck.audio {
		recheckGate = &audioGate{svc: orgSvc, probesLeft: maxAudioGateProbesPerRun}
	}

	// copyIDs[i] is the id the organized copy of booksToOrganize[i] is
	// created under when lockBooks is set: minted before the book is locked
	// and held with it (lockBatchBook), so the new row is held from before it
	// exists. Unused by a book that is renamed in place.
	copyIDs := make([]string, len(booksToOrganize))
	if lockBooks {
		for i := range copyIDs {
			copyIDs[i] = ulid.Make().String()
		}
	}

	// organizeOne is one book's organize: file operations, rows, iTunes
	// write-back and progress. The caller holds the book's lock
	// (internal/booklock) when lockBooks is set.
	organizeOne := func(workerOrg *Organizer, i int) {
		book := booksToOrganize[i]
		if lockBooks {
			// booksToOrganize was read before any lock, and a book pass 2
			// waited for is exactly one the scanner has just merged: its
			// title/author (the target path) and every column
			// CreateOrganizedVersion copies onto the library copy may have
			// changed. Re-read under the scan lock, as the single-book path
			// does, and organize the row as it is now.
			fresh, err := orgSvc.db.GetBookByID(book.ID)
			switch {
			case err != nil:
				log.Error("Organize: re-read %s under its scan lock: %v", book.ID, err)
				statsMu.Lock()
				stats.Failed++
				statsMu.Unlock()
				progressCounter.Add(1)
				return
			case fresh == nil:
				log.Info("Organize: %s skipped: the book was deleted before its turn", book.ID)
				statsMu.Lock()
				stats.Skipped++
				statsMu.Unlock()
				progressCounter.Add(1)
				return
			}
			// The listing may carry hydrated Author/Series projections the
			// stored row does not. They stay valid only while the ids they
			// project are unchanged; otherwise the organizer resolves the new
			// ids itself (expandPattern falls back to AuthorID/SeriesID).
			if fresh.Author == nil && sameIntPtr(fresh.AuthorID, book.AuthorID) {
				fresh.Author = book.Author
			}
			if fresh.Series == nil && sameIntPtr(fresh.SeriesID, book.SeriesID) {
				fresh.Series = book.Series
			}
			listed := book
			book = *fresh
			if AwaitsFirstPlacement(&listed) && !AwaitsFirstPlacement(&book) {
				// Another run brought it into the library (or hid or trashed it)
				// after the filter chose it. A second copy is not wanted.
				log.Info("Organize: %s skipped: it was placed or put away before its turn", book.ID)
				statsMu.Lock()
				stats.Skipped++
				stats.addCollision(OutcomeAlreadyPlaced, 1)
				statsMu.Unlock()
				progressCounter.Add(1)
				return
			}
			if recheck != nil && recheck.confirmed && !orgSvc.detailsConfirmed(&book, log) {
				log.Info("Organize: %s skipped: its match was taken back before its turn", book.ID)
				statsMu.Lock()
				stats.Skipped++
				stats.addCollision(OutcomeNeedsMetadata, 1)
				statsMu.Unlock()
				progressCounter.Add(1)
				return
			}
			if recheckGate != nil && bookIsInLibrary(&listed, recheck.rootDir) && !bookIsInLibrary(&book, recheck.rootDir) {
				// The filter saw this book inside the library and so did not
				// gate it; it is outside now. Gate it as the filter would have.
				if reason := recheckGate.judge(&book, log); reason != "" {
					log.Warn("Organize: holding back %s: it moved out of the library after the filter and %s", book.ID, reason)
					statsMu.Lock()
					stats.Skipped++
					stats.addCollision(OutcomeUnreadableAudio, 1)
					statsMu.Unlock()
					progressCounter.Add(1)
					return
				}
			}
		}

		if scope != nil {
			// Re-check the folder scope on the row about to be organized (see
			// the function comment). Under lockBooks the scan cannot change it
			// again before OrganizeOneBook runs. Read the rows from the same
			// store OrganizeOneBook acts on (GetBookFiles, the durable store),
			// not the batched in-memory read: when memdb is flagged
			// known-incomplete a missing outside row would read as "every file
			// is inside" and the outside file would be organized.
			fullRows, rowsErr := orgSvc.db.GetBookFiles(book.ID)
			if rowsErr != nil {
				log.Error("Organize: re-read book_files of %s to re-check the folder scope: %v", book.ID, rowsErr)
				statsMu.Lock()
				stats.Failed++
				statsMu.Unlock()
				progressCounter.Add(1)
				return
			}
			rows := make([]database.BookFileCore, 0, len(fullRows))
			for i := range fullRows {
				rows = append(rows, fullRows[i].Core())
			}
			if verdict := scope.admit(book.FilePath, rows); verdict != scopeInside {
				outcome := verdict.outcome()
				if outcome == "" {
					// scopeOutside: nothing it would touch is in the folder
					// any more. Not part of this run, but it WAS listed (and
					// counted in Total), so it is counted rather than dropped.
					outcome = OutcomeLeftFolderScope
				}
				log.Info("Organize: %s skipped: %s (re-checked as it is now)", book.ID, outcome)
				statsMu.Lock()
				stats.Skipped++
				stats.addCollision(outcome, 1)
				statsMu.Unlock()
				progressCounter.Add(1)
				return
			}
		}

		// Policy check: skip books tagged policy:no-organize.
		if tags, err := orgSvc.db.GetBookTags(book.ID); err == nil {
			if policy.EvaluatePolicy(tags).NoOrganize {
				log.Debug("organize: skipping book %s — policy:no-organize tag", book.ID)
				statsMu.Lock()
				stats.Skipped++
				statsMu.Unlock()
				progressCounter.Add(1)
				return
			}
		}

		oldPath := book.FilePath

		// A protected original whose only library copy of its own file was
		// merged away is not "a book with no copy yet": organizing it would lay
		// a second organized file beside the merged one's. A merged copy that
		// still holds the original's hash is caught by OrganizeBook's same-hash
		// backstop (library_copy_exists); one whose tags were written and that
		// a scan re-hashed is not, and used to come out as a _copy1 sibling.
		// A counted skip, like library_copy_exists, never a failure. The
		// single-book organize and its preview answer the same case with a
		// 409 (ResolveOrganizeSubject).
		if _, rerr := ResolveOrganizeSubject(orgSvc.ResolveLibraryCopy, &book); rerr != nil {
			if retired, ok := errors.AsType[*LibraryCopyRetiredError](rerr); ok {
				log.Warn("Organize: %s not copied -- %s", book.Title, retired.Error())
				statsMu.Lock()
				stats.Skipped++
				stats.addCollision(CollisionLibraryCopyRetired, 1)
				statsMu.Unlock()
				if operationID != "" {
					if cerr := database.RecordOperationChange(orgSvc.db, &database.OperationChange{
						ID:          ulid.Make().String(),
						OperationID: operationID,
						BookID:      book.ID,
						ChangeType:  "organize_skipped",
						FieldName:   "file_path",
						OldValue:    oldPath,
						NewValue:    CollisionLibraryCopyRetired + ": its only library copy " + retired.CopyID + " was merged away",
					}); cerr != nil {
						log.Warn("Organize: record retired-library-copy skip for %s: %v", book.ID, cerr)
					}
				}
				progressCounter.Add(1)
				return
			}
		}

		if target, collapsed := fragmentCollapsed[book.ID]; collapsed {
			orgSvc.recordFragmentCollapse(&book, target)
			log.Debug("Organize: %s not moved — %s: another book from %s targets %s", book.Title, OutcomeFragmentCollapse, filepath.Dir(oldPath), target)
			statsMu.Lock()
			stats.Skipped++
			stats.addCollision(OutcomeFragmentCollapse, 1)
			statsMu.Unlock()
			progressCounter.Add(1)
			return
		}

		// --- Step 1: File operations ---
		var newPath string
		var landing *Landing
		var err error

		// Same decision as the post-scan auto-organize hook, via one
		// shared method — see OrganizeOneBook for why that matters.
		// The DB-update step below branches on landing.InPlace, the
		// decision OrganizeOneBook actually took, not on a prefix
		// test of its own.
		landing, err = orgSvc.OrganizeOneBook(workerOrg, &book, log)
		if landing != nil {
			newPath = landing.Path
		}

		// Detection-only collision check (DEC-11): record which book
		// claimed newPath first, and flag when a DIFFERENT book's
		// path collides with an already-claimed one. This runs
		// before any of the branching below so detection happens
		// regardless of which branch (already-correct/in-place/
		// versioned) the book takes, and it does not alter any of
		// those branches' outcomes. A failed organize (err != nil)
		// or an empty newPath is not recorded as a claim, since it
		// cannot collide with anything. The check-then-set happens
		// under one lock acquisition so two workers computing the
		// same newPath at the same instant cannot both observe
		// "unclaimed" and both skip the counter.
		if err == nil && newPath != "" {
			pathMu.Lock()
			if otherBookID, claimed := claimedPaths[newPath]; claimed && otherBookID != book.ID {
				metrics.RecordOrganizeTargetPathCollision()
				log.Warn("organize: target path collision — two different books would organize to the same path: path=%s book_id=%s other_book_id=%s", newPath, book.ID, otherBookID)
			} else if !claimed {
				claimedPaths[newPath] = book.ID
			}
			pathMu.Unlock()
		}

		// --- Step 2: DB operations ---
		var commitErr error
		if hasCopy, ok := errors.AsType[*LibraryCopyExistsError](err); ok {
			// The book's content is already in the library as its own
			// library copy (same hash, same version group). Nothing to
			// do and nothing wrong: a skip, not a failure, and the
			// copy itself is organized as its own row.
			log.Debug("Organize: %s not copied — %s", book.Title, hasCopy.Error())
			statsMu.Lock()
			stats.Skipped++
			stats.addCollision(CollisionLibraryCopyExists, 1)
			statsMu.Unlock()
			if operationID != "" {
				if cerr := database.RecordOperationChange(orgSvc.db, &database.OperationChange{
					ID:          ulid.Make().String(),
					OperationID: operationID,
					BookID:      book.ID,
					ChangeType:  "organize_skipped",
					FieldName:   "file_path",
					OldValue:    oldPath,
					NewValue:    CollisionLibraryCopyExists + ": already has library copy " + hasCopy.CopyID,
				}); cerr != nil {
					log.Warn("Organize: record library-copy skip for %s: %v", book.ID, cerr)
				}
			}
		} else if conflict, ok := errors.AsType[*DestinationConflictError](err); ok {
			// A declined destination conflict is a counted outcome, not a
			// failure: one debug line per pair here, one tally line per
			// batch below.
			log.Debug("Organize: %s not moved — %s", book.Title, conflict.Error())
			statsMu.Lock()
			stats.Skipped++
			stats.addCollision(conflict.Category, 1)
			statsMu.Unlock()
			if operationID != "" {
				orgSvc.recordChange(&database.OperationChange{
					ID:          ulid.Make().String(),
					OperationID: operationID,
					BookID:      book.ID,
					ChangeType:  "organize_skipped",
					FieldName:   "file_path",
					OldValue:    oldPath,
					NewValue:    conflict.Category + ": " + conflict.Reason,
				})
			}
		} else if err != nil {
			log.Warn("Failed to organize %s: %s", book.Title, err.Error())
			statsMu.Lock()
			stats.Failed++
			statsMu.Unlock()

			if operationID != "" {
				orgSvc.recordChange(&database.OperationChange{
					ID:          ulid.Make().String(),
					OperationID: operationID,
					BookID:      book.ID,
					ChangeType:  "organize_failed",
					FieldName:   "file_path",
					OldValue:    oldPath,
					NewValue:    err.Error(),
				})
			}
		} else {
			// One row-writing path for every caller. The
			// already-correct / in-place / versioned branch lived
			// inline here until 2026-09-02, and every other caller
			// of OrganizeOneBook (the batch-save op, the folder
			// auto-scan, metafetch's library copy) had grown its own
			// copy of it -- three of them skipping the row writes.
			var outcome LandingOutcome
			if lockBooks {
				// The id the copy is created under, held with the book
				// (lockBatchBook) since before the copy exists.
				landing.CopyID = copyIDs[i]
			}
			outcome, _, commitErr = orgSvc.CommitLanding(&book, landing, operationID, log)
			statsMu.Lock()
			switch {
			case commitErr != nil:
				stats.Failed++
			case outcome == LandingUnchanged:
				stats.AlreadyCorrect++
			case outcome == LandingRenamed:
				stats.ReOrganized++
			case outcome == LandingAdopted:
				stats.Skipped++
			default:
				stats.Organized++
			}
			if commitErr == nil && landing != nil && landing.Resolution != nil {
				stats.addCollision(landing.Resolution.Outcome, 1)
			}
			statsMu.Unlock()
		}

		// --- Step 3: Progress reporting ---
		count := progressCounter.Add(1)
		if count%50 == 0 || count == int64(len(booksToOrganize)) {
			log.UpdateProgress(int(count), len(booksToOrganize),
				fmt.Sprintf("Organizing: %d/%d books", count, len(booksToOrganize)))
		}
	}

	// deferred collects the books pass 1 found held by a library scan.
	var deferredMu sync.Mutex
	var deferred []int

	// runPass organizes indices with numWorkers workers. waitCtx is nil on
	// pass 1 (try-lock, defer the busy) and the shared deadline on pass 2.
	runPass := func(indices []int, waitCtx context.Context) {
		jobs := make(chan int, numWorkers*2)
		var wg sync.WaitGroup
		for range numWorkers {
			wg.Go(func() {
				workerOrg := orgSvc.newOrganizer()

				for i := range jobs {
					// Cancellation is checked HERE as well as in the feeder below.
					// Checking only the feeder stops new work being queued but lets
					// the eight workers drain everything already buffered, so a
					// cancelled organize kept moving files after the user asked it
					// to stop. ctx covers the cases log.IsCanceled() cannot see at
					// all — the HTTP client disconnecting, and server shutdown.
					if ctx.Err() != nil || log.IsCanceled() {
						statsMu.Lock()
						stats.Skipped++
						statsMu.Unlock()
						progressCounter.Add(1)
						continue
					}
					if !lockBooks {
						organizeOne(workerOrg, i)
						continue
					}
					// The book's lock (internal/booklock): its core ref, so
					// another run's item or scan batch holding it excludes
					// this organize, then its scan lock.
					var release func()
					if waitCtx == nil {
						r, lerr := orgSvc.lockBatchBook(&booksToOrganize[i], copyIDs[i], func(ids []string) (func(), error) {
							rel, ok, err := booklock.TryHold(ctx, ids...)
							switch {
							case err != nil:
								return nil, err
							case !ok:
								return nil, errBatchBookBusy
							}
							return rel, nil
						})
						if lerr != nil {
							deferredMu.Lock()
							deferred = append(deferred, i)
							deferredMu.Unlock()
							continue
						}
						release = r
					} else {
						r, err := orgSvc.lockBatchBook(&booksToOrganize[i], copyIDs[i], func(ids []string) (func(), error) {
							return holdNowOrWait(ctx, waitCtx, ids)
						})
						if err != nil && !errors.Is(err, errBatchBookBusy) && waitCtx.Err() == nil {
							// Not a busy book: the lock set could not be built
							// (its version group did not read) or the lock
							// failed. A failure, not a skip for the next run.
							log.Warn("Organize: %s not organized: its lock set could not be taken: %v", booksToOrganize[i].Title, err)
							statsMu.Lock()
							stats.Failed++
							statsMu.Unlock()
							progressCounter.Add(1)
							continue
						}
						if err != nil {
							log.Info("Organize: %s skipped: a library scan is still reading it; the next organize picks it up", booksToOrganize[i].Title)
							statsMu.Lock()
							stats.Skipped++
							stats.addCollision(OutcomeScanBusy, 1)
							statsMu.Unlock()
							progressCounter.Add(1)
							continue
						}
						release = r
					}
					func() {
						defer release()
						organizeOne(workerOrg, i)
					}()
				}
			})
		}

		// Feed jobs — cancellation checked here AND in the worker loop above.
		for _, i := range indices {
			if ctx.Err() != nil {
				log.Info("Organize canceled: %s", ctx.Err().Error())
				stats.Canceled = true
				break
			}
			if log.IsCanceled() {
				log.Info("Organize canceled")
				stats.Canceled = true
				break
			}
			jobs <- i
		}
		close(jobs)
		wg.Wait()
	}

	all := make([]int, len(booksToOrganize))
	for i := range all {
		all[i] = i
	}
	runPass(all, nil)
	if len(deferred) > 0 {
		if stats.Canceled || ctx.Err() != nil || log.IsCanceled() {
			// Canceled during pass 1: the set-aside books never get a pass
			// 2. Count them, or Skipped+Organized+Failed would not add up to
			// the books handed in.
			statsMu.Lock()
			stats.Skipped += len(deferred)
			stats.addCollision(OutcomeScanBusy, len(deferred))
			statsMu.Unlock()
			progressCounter.Add(int64(len(deferred)))
		} else {
			waitCtx, cancel := context.WithTimeout(ctx, organizeBookLockWait)
			runPass(deferred, waitCtx)
			cancel()
		}
	}

	stats.AlreadyCorrect += orgSvc.stampAlreadyCorrect(ctx, alreadyCorrect, operationID, log, lockBooks)

	// One tally line per batch instead of one error line per pair.
	if tally := formatCollisionTally(stats.Collisions); tally != "" {
		log.Info("Organize destination conflicts: %s", tally)
	}
	// Once per run, not once per book (each of those is a debug line): moves held
	// back for the Deluge list are not a property of the books and clear by
	// themselves, but a run that moves nothing for that reason must be visible.
	if n := stats.Collisions[OutcomeProtectedListNotLoaded]; n > 0 {
		log.Warn("Organize: %d in-place move(s) held back, not failed: %s", n, ProtectedListNotLoadedReason)
	}

	summary := formatOrganizeSummary(stats)
	log.Info("%s", summary)

	// Record summary as operation change
	if operationID != "" {
		orgSvc.recordChange(&database.OperationChange{
			ID:          ulid.Make().String(),
			OperationID: operationID,
			BookID:      "",
			ChangeType:  "organize_summary",
			FieldName:   "stats",
			OldValue:    "",
			NewValue: fmt.Sprintf("organized:%d re_organized:%d already_correct:%d skipped:%d failed:%d total:%d held:%d%s",
				stats.Organized, stats.ReOrganized, stats.AlreadyCorrect, stats.Skipped, stats.Failed, stats.Total,
				stats.heldTotal(), formatHeldDetail(stats.Held)),
		})
	}

	return stats
}

// OrganizeOneBook applies the correct organize strategy for one book and
// returns its new path.
//
// There are three, and picking the wrong one fails outright rather than
// degrading:
//
//	already under RootDir            -> ReOrganizeInPlace
//	file_path is a dir OR >1 rows    -> OrganizeDirectoryBook (multi-file book)
//	otherwise                        -> Organizer.OrganizeBook (single file)
//
// The ">1 rows" half of the middle test is what the HTTP handler and the
// batch-save op used; the worker loop used to look only at file_path. A
// multi-row book whose file_path names its first FILE therefore went down the
// single-file path here and every one of its rows was stamped with that one
// organized path. CreateOrganizedVersion now refuses that shape outright, and
// this decides it the same way as the other two callers so it never arises.
//
// WHY THIS IS A METHOD AND NOT AN INLINE `if`: this branch used to live only
// inside organizeBooksHeld' worker loop. The post-scan auto-organize hook in
// package server called Organizer.OrganizeBook directly, so every multi-file
// book it touched failed with
//
//	cannot organize %q: file_path %s is a directory but single-file organize
//	was requested — use organizeDirectoryBook for multi-file books
//
// Measured on production 2026-08-11: 588 failures of exactly that shape in a
// single post-scan run. Both call sites now share one decision, so a third
// caller cannot reintroduce the same omission by copying the wrong half.
//
// The result is a Landing rather than a path so that the caller which turns it
// into DB rows (CreateOrganizedVersion) sees what actually landed, not a path
// it has to re-derive a plan from.
func (orgSvc *Service) OrganizeOneBook(org *Organizer, book *database.Book, log logger.Logger) (*Landing, error) {
	if book == nil {
		return nil, fmt.Errorf("cannot organize: book is nil")
	}
	oldPath := book.FilePath
	if libroot.Dir() != "" && pathutil.IsWithin(oldPath, libroot.Dir()) {
		return orgSvc.inPlaceLanding(book, log)
	}
	bookFiles, err := orgSvc.db.GetBookFiles(book.ID)
	if err != nil {
		return nil, fmt.Errorf("cannot load segments for %s (%s): %w", book.Title, book.ID, err)
	}
	// Here, not only in the audio gate, because the metadata apply and an organize
	// of one named book make library copies without passing it.
	if err := checkNoGaps(book, bookFiles); err != nil {
		return nil, fmt.Errorf("not copying %s (%s) into the library: %w", book.Title, book.ID, err)
	}
	isDir := len(bookFiles) > 1
	if !isDir {
		if info, statErr := os.Stat(oldPath); statErr == nil && info.IsDir() {
			isDir = true
		}
	}
	if isDir {
		return orgSvc.organizeDirectoryBookRows(org, book, bookFiles, log)
	}
	return org.OrganizeSingleFile(book)
}

// inPlaceLanding moves a book already under RootDir to its target and returns
// the Landing, without recording anything: the caller commits it
// (CommitLanding), which writes the undo rows.
func (orgSvc *Service) inPlaceLanding(book *database.Book, log logger.Logger) (*Landing, error) {
	oldPath := book.FilePath
	oldState := ""
	if book.LibraryState != nil {
		oldState = *book.LibraryState
	}
	// A multi-file book whose path is one of its files: every file moves
	// and the landing carries each move, which CommitLanding records row
	// by row so an undo can put each file back.
	if info, statErr := os.Stat(oldPath); statErr == nil {
		present, ok, mfErr := orgSvc.multiFileInPlaceRows(book, info)
		if mfErr != nil {
			return nil, mfErr
		}
		if ok {
			newPath, moves, err := orgSvc.reOrganizeMultiFileInPlace(book, present, log)
			if err != nil {
				return nil, err
			}
			return &Landing{Path: newPath, SourcePath: oldPath, SourceLibraryState: oldState, InPlace: true,
				MultiFile: true, FileMoves: moves}, nil
		}
	}
	newPath, res, err := orgSvc.reOrganizeInPlace(book, log)
	if err != nil {
		return nil, err
	}
	// SourcePath and SourceLibraryState are captured BEFORE
	// reOrganizeInPlace, which rewrites book.FilePath and
	// book.LibraryState on this same pointer as it moves the file.
	return &Landing{Path: newPath, SourcePath: oldPath, SourceLibraryState: oldState, InPlace: true, Resolution: res}, nil
}

// ReOrganizeInPlaceRecorded is ReOrganizeInPlace for a caller running under an
// operation: the move is committed through CommitLanding, so it is recorded
// (organize_rename, or per-file book_file_move rows for a multi-file book) and
// can be undone. ReOrganizeInPlace records nothing; a multi-file move made
// through it could never be put back.
func (orgSvc *Service) ReOrganizeInPlaceRecorded(book *database.Book, operationID string, log logger.Logger) (string, error) {
	if book == nil {
		return "", fmt.Errorf("cannot organize: book is nil")
	}
	landing, err := orgSvc.inPlaceLanding(book, log)
	if err != nil {
		return "", err
	}
	if _, _, err := orgSvc.CommitLanding(book, landing, operationID, log); err != nil {
		return landing.Path, err
	}
	return landing.Path, nil
}

// OrganizeDirectoryBook handles organizing a multi-file book where file_path is a directory.
// It always uses book_files from the database — no directory scanning fallback.
// Returns the Landing: target directory, the source->organized map of every
// planned file (a directory landing is all-or-nothing, see
// organizeBookDirectory) and the files it created.
func (orgSvc *Service) OrganizeDirectoryBook(org *Organizer, book *database.Book, log logger.Logger) (*Landing, error) {
	bookFiles, err := orgSvc.db.GetBookFiles(book.ID)
	if err != nil {
		return nil, fmt.Errorf("cannot load segments for %s (%s): %w", book.Title, book.ID, err)
	}
	return orgSvc.organizeDirectoryBookRows(org, book, bookFiles, log)
}

// organizeDirectoryBookRows is OrganizeDirectoryBook with the book_file rows
// already in hand, so OrganizeOneBook — which has to read them to decide the
// strategy — does not read them twice.
func (orgSvc *Service) organizeDirectoryBookRows(org *Organizer, book *database.Book, bookFiles []database.BookFile, log logger.Logger) (*Landing, error) {
	if len(bookFiles) == 0 {
		return nil, fmt.Errorf("no segments tracked for %q (id=%s) — run a library scan to detect files in %s", book.Title, book.ID, book.FilePath)
	}

	// Pass rows flagged Missing through as well: OrganizeBookDirectory skips
	// them for copying but counts them for track numbering, so a book whose
	// files are temporarily missing keeps the numbering it will have when they
	// come back. Filtering them here would renumber the book instead.
	//
	// The empty-FilePath skip below is only for the present/missing counters --
	// planTargetPaths drops those rows itself, deliberately, so that this and
	// the two row-writing paths cannot disagree about the row set. Do not treat
	// this loop as the thing that makes the plan correct.
	var segments []database.BookFile
	missingCount, presentCount := 0, 0
	for _, bf := range bookFiles {
		if bf.FilePath == "" {
			continue
		}
		if bf.Missing {
			missingCount++
		} else {
			presentCount++
		}
		segments = append(segments, bf)
	}

	if presentCount == 0 {
		return nil, fmt.Errorf("all %d segments for %q (id=%s) marked missing on disk — re-scan to verify, or restore from backup", missingCount, book.Title, book.ID)
	}

	log.Info("Organizing %d segment file(s) for %s (from book_files)", presentCount, book.Title)

	landing, err := org.organizeBookDirectory(book, segments)
	if conflict, ok := errors.AsType[*DestinationConflictError](err); ok {
		src, _ := os.Stat(conflict.Source)
		dst, _ := os.Lstat(conflict.Target)
		if src != nil && dst != nil && !OrganizeCollisionBlocked(orgSvc.db, book.ID, conflict.Target, conflict.Source, func() string {
			return orgSvc.skipEvidence(book, conflict.Source, conflict.Target, src.Size(), dst.Size())
		}) {
			orgSvc.recordOrganizeSkip(book, conflict.Category, conflict.Reason, conflict.Source, src, conflict.Target, dst)
		}
	}
	if err != nil {
		return nil, err
	}

	// The "pathMap is empty" case is now rejected inside OrganizeBookDirectory
	// itself, so it arrives here as a non-nil err above. It used to be checked
	// only here, which left the other two callers of OrganizeBookDirectory
	// (ensureLibraryCopy, organizeMultiFileBook) pointing books at directories
	// nothing had been copied into.
	//
	// The stat check below is NOT redundant with it: pathMap records what
	// organize believed it wrote, and this verifies the files are still there.
	copiedCount := 0
	for _, dstPath := range landing.Files {
		if _, statErr := os.Stat(dstPath); statErr == nil {
			copiedCount++
		}
	}
	if copiedCount == 0 {
		return nil, fmt.Errorf("organize produced 0 files for %s — all copies failed", book.Title)
	}

	return landing, nil
}

// resolveOrganizedFilePath decides what file_path an organized book_file row
// should carry: the path the file LANDED at, or its source path if it did not
// land. `landed` is Landing.Files from the organize that just ran.
//
// There is deliberately no disk tiebreaker here. Until 2026-09-02 this took a
// recomputed PLAN and adopted the planned target whenever a file existed there
// — which, when two books planned the same target, pointed the loser's row at
// the winner's audio. Whether a file at the planned path is this book's file
// was already decided (by hash) inside OrganizeBookDirectory; the answer is in
// `landed`, and a stat cannot improve on it.
//
// A directory landing is all-or-nothing, so a present row that was planned is
// always in `landed`, and createOrganizedVersion refuses rows that changed
// after planning (rowsChangedSincePlan) before it gets here. A row that is NOT
// there is not a failed copy, and the message must not say it was.
func resolveOrganizedFilePath(srcPath string, landed map[string]string, log logger.Logger) string {
	dstPath, ok := landed[srcPath]
	if !ok || dstPath == "" {
		log.Warn("organize: %q was not part of this landing; its row keeps the source path", srcPath)
		return srcPath
	}
	return dstPath
}

// rollbackOrganizedVersion undoes a partially-built organized copy after the
// per-file copy failed, so the caller can return an error instead of falling
// through to the version-group handover that demotes the original.
//
// Order matters: the author links and the book row go first, then the files on
// disk. If the process dies midway, a row with no file is recoverable (a rescan
// re-reads it); a file with no row is invisible to the library and is what the
// next organize would collide with.
//
// WHAT THIS DOES NOT CLEAN, deliberately:
//   - The book_file rows. There are none — BatchCreateBookFiles is atomic, so a
//     failed copy wrote zero rows. A CreateBookFile loop here would have needed
//     per-row cleanup AND an iTunes PID restore; that is why the loop was replaced.
//   - The BookPathChange row RecordPathChange wrote for this book ID. Path
//     changes are read per book, so a deleted book's changes are unreachable
//     rather than wrong, and no interface method exposes deleting one. It is an
//     orphan audit row, and it is the reason this is called a rollback and not a
//     transaction.
//
// DeleteBook tears down the book's book_authors junction row itself (it stages
// the delete under the book_authors stripe, PebbleStore.DeleteBook) but NOT its
// book_file rows, which it refuses to orphan (database.ErrBookOwnsFiles). The
// author links are therefore not cleared here: clearing them first and then
// failing the delete would leave a live book with no author, and a clear after
// a successful delete would write a junction row for a book that is gone.
//
// On disk it removes ONLY landing.Created — the files this organize wrote —
// and then the target directory if that left it empty (unlinkCreated, shared
// with the in-flight directory rollback in organizeBookDirectory). It used to
// os.RemoveAll the whole target directory, which is wrong twice over: a
// directory book whose target already held another book's files (the
// same-title collision that skips those targets) would have had the OTHER
// book deleted, and a single-file organize whose target was an earlier copy
// this book's row already owned (OrganizeBook returns it with mode "") would
// have had that earlier copy deleted. An adopted file was there before this
// run and is not ours to remove.
func (orgSvc *Service) rollbackOrganizedVersion(newBookID string, landing *Landing, log logger.Logger) {
	if newBookID != "" {
		if err := orgSvc.db.DeleteBook(newBookID); err != nil {
			// The book row survives, so the files this organize wrote must
			// survive with it: if the delete was refused because rows name
			// the book (database.ErrBookOwnsFiles — the "no rows" claim in the
			// comment above turned out false), those rows point at exactly
			// these files, and removing them would leave a live book with
			// missing audio. Keep the files; an extra copy on disk is
			// recoverable, deleted audio is not.
			log.Warn("organize: rollback could not delete the organized book row %s: %v — keeping the files this organize wrote (%d), since the surviving row may point at them",
				newBookID, err, createdCount(landing))
			return
		}
	}

	RemoveCreated(landing, newBookID, log)
}

func createdCount(landing *Landing) int {
	if landing == nil {
		return 0
	}
	return len(landing.Created)
}

// RemoveCreated is the on-disk half of an organize rollback: it removes the
// files a Landing wrote (Created) and then the landing directory if that left
// it empty. owner names the book the landing was for, in log lines only.
//
// Exported because every caller that commits a landing to its own rows -- the
// iTunes importer repoints the imported book's rows rather than versioning
// them -- needs the same rollback when its row write fails, and the rules are
// not obvious: only Created is removed (an adopted file, or a copy an earlier
// organize made, is not ours), containment is ensureUnderRoot rather than a
// prefix test, and with no root configured nothing is removed at all.
func RemoveCreated(landing *Landing, owner string, log logger.Logger) {
	if landing == nil || len(landing.Created) == 0 {
		return
	}
	root := libroot.Dir()
	if root == "" {
		// Without a root there is no containment guard, and a rollback that
		// cannot prove a path is ours must not remove it. That leaves files on
		// disk with no row — the next organize's collision — so this is an
		// Error naming every one of them, not a silent return.
		log.Error("organize: rollback cannot remove %d file(s) written for %s because root_dir is unset; left on disk with no row: %s",
			len(landing.Created), owner, strings.Join(landing.Created, ", "))
		return
	}
	dir := ""
	if landing.IsDir() {
		dir = landing.Path
		if err := ensureUnderRoot(dir, root); err != nil {
			// Same guard the files get. Only an EMPTY directory can be
			// removed, so this is symmetry rather than a live hole, but a
			// rollback that cannot prove a path is ours must not touch it.
			log.Error("organize: rollback for %s will not remove directory %s: %v", owner, dir, err)
			dir = ""
		}
	}
	// Containment is ensureUnderRoot (separator-aware), not a bare prefix
	// test: /library2/x is not under /library. Organize COPIES and the
	// original survives as the source row, so removing the copy destroys no
	// audio; the directory goes only if that left it empty.
	if leftover := unlinkCreated(landing.Created, root, dir); len(leftover) > 0 {
		log.Error("organize: rollback for %s could not remove %d file(s), left on disk with no row: %s",
			owner, len(leftover), strings.Join(leftover, ", "))
	}
}

// CreateOrganizedVersion creates a new book record for the organized copy and links it to the original.
//
// It holds the book's version-group key (VersionGroupLockKey, through
// VersionGroupLocker when the server wires one) from before the new row is
// created until the row and its book_file rows are written or rolled back.
// metafetch looks library copies up under the same key, so it never finds a
// version this call is still making, and never makes a second copy for the
// group while this one is being made. Until 2026-09-12 organize took no key:
// Organize Library and batch save's organize could make a version of a group
// alongside metafetch's library copy, and metafetch could find and write a
// version whose rows this call had not written yet, or was rolling back.
// Nothing is locked under the key (ApplyOrganizedFileMetadata and
// ComputeITunesPath take none).
func (orgSvc *Service) CreateOrganizedVersion(book *database.Book, landing *Landing, operationID string, log logger.Logger) (*database.Book, error) {
	return orgSvc.createOrganizedVersion(book, landing, operationID, log, false)
}

// CreateOrganizedVersionFollowTorrents is CreateOrganizedVersion for the
// single-book organize request, the one organize flow that moved the original's
// torrents (HEAD's NotifyDelugeAfterOrganize, which the staged follow-up
// replaced, F6-03): the copy's row commits together with the staged
// follow-up that starts the run moving the original book's Active torrents to
// the copy's stored path. The
// bulk organize, library clone and metadata-apply callers use
// CreateOrganizedVersion and move nothing, as they never did.
func (orgSvc *Service) CreateOrganizedVersionFollowTorrents(book *database.Book, landing *Landing, operationID string, log logger.Logger) (*database.Book, error) {
	return orgSvc.createOrganizedVersion(book, landing, operationID, log, true)
}

// createOrganizedVersion is the body of both; followTorrents selects
// CreateBookWithRelocation for the copy's row.
func (orgSvc *Service) createOrganizedVersion(book *database.Book, landing *Landing, operationID string, log logger.Logger, followTorrents bool) (*database.Book, error) {
	if landing == nil || landing.Path == "" {
		return nil, fmt.Errorf("organize: no landing for %s (%s) — refusing to create an organized version from nothing", book.Title, book.ID)
	}
	// An in-place landing moved this book's own files; the row to update is
	// the book itself. Minting a second book row here would leave two rows on
	// one set of files — the #3046 M2 hole — and a failure past this point
	// would "roll back" by unlinking files the book still owns. Callers branch
	// on InPlace before calling; this refusal is for the caller that forgets.
	if landing.InPlace {
		return nil, fmt.Errorf("organize: landing for %s (%s) is in place at %s — the existing row must be updated, not versioned", book.Title, book.ID, landing.Path)
	}
	if orgSvc.VersionGroupLocker != nil {
		release := orgSvc.VersionGroupLocker(VersionGroupLockKey(book))
		defer release()
	}
	newPath := landing.Path
	isDir := landing.IsDir()
	newBookID := landing.CopyID
	if newBookID == "" {
		newBookID = ulid.Make().String()
	}
	isPrimary := true
	isNotPrimary := false
	organizedState := "organized"

	// Determine or create version group
	versionGroupID := ""
	joinedExistingGroup := false
	if book.VersionGroupID != nil && *book.VersionGroupID != "" {
		versionGroupID = *book.VersionGroupID
		joinedExistingGroup = true
	} else {
		versionGroupID = ulid.Make().String()
	}

	// A group may already have elected a primary. This happens routinely: a
	// newly downloaded copy of a book the library already owns gets hash-matched
	// into the existing book's version group by the scanner, and organize then
	// runs against the new row. Below, only `book` (this call's own source row)
	// is demoted — the group's pre-existing organized primary is not, so
	// claiming primary here would leave the group with two.
	//
	// Deliberately: the NEW record yields, rather than the incumbent being
	// demoted. The incumbent is the copy that has already been through metadata
	// enrichment and sits under a real author directory; the new one is
	// frequently still `Unknown Author` because organize can run before
	// enrichment. Demoting the incumbent would make the worse-named record the
	// one the UI shows.
	//
	// This left 10,780 groups holding surplus primaries in production before it
	// was guarded — see
	// docs/audits/2026-08-13-mass-reorganize-duplicated-14tb-under-unknown-author.md
	//
	// "Incumbent wins" holds only while the incumbent is a copy ABS can show.
	// When it is not (not organized, files missing, or outside the library
	// root under versionprimary's eligibility rule), the new copy is still
	// created non-primary here, and the hand-off at the end of this function
	// (versionprimary.EnsureSinglePrimary, once the new row and its files
	// exist and the source row is demoted) crowns the best eligible member,
	// normally this new copy.
	//
	// A failed read REFUSES the organize (since 2026-09-24): creating a
	// primary without knowing whether the group already has one is how
	// groups got two.
	// Create the new organized book record (copy of metadata)
	newBook := database.Book{
		ID:                   newBookID,
		Title:                book.Title,
		AuthorID:             book.AuthorID,
		Narrator:             book.Narrator,
		SeriesID:             book.SeriesID,
		FilePath:             newPath,
		Format:               book.Format,
		FileSize:             book.FileSize,
		FileHash:             book.FileHash,
		OriginalFileHash:     book.OriginalFileHash,
		Duration:             book.Duration,
		Bitrate:              book.Bitrate,
		SampleRate:           book.SampleRate,
		Channels:             book.Channels,
		BitDepth:             book.BitDepth,
		Codec:                book.Codec,
		Edition:              book.Edition,
		Language:             book.Language,
		Publisher:            book.Publisher,
		PrintYear:            book.PrintYear,
		AudiobookReleaseYear: book.AudiobookReleaseYear,
		ISBN10:               book.ISBN10,
		ISBN13:               book.ISBN13,
		ASIN:                 book.ASIN,
		CoverURL:             book.CoverURL,
		OpenLibraryID:        book.OpenLibraryID,
		HardcoverID:          book.HardcoverID,
		GoogleBooksID:        book.GoogleBooksID,
		OriginalFilename:     book.OriginalFilename,
		LibraryState:         &organizedState,
		VersionGroupID:       &versionGroupID,
		IsPrimaryVersion:     &isPrimary,
		Quality:              book.Quality,
		// The copy is the same book the user added, not a new one: it lists as
		// added when the source was added. Its own CreatedAt (stamped by
		// CreateBook) is the organize time, and until 2026-12-02 every "added"
		// surface read that, so an organize batch of old books took over
		// AudioBooth's Recently Added shelf. book is a page projection
		// (ToBook), which carries AddedAt and CreatedAt.
		AddedAt: database.InheritedAddedAt(book),
	}

	inheritWorkFields(&newBook, orgSvc.workFieldSource(book, log))

	if !isDir {
		orgSvc.ApplyOrganizedFileMetadata(&newBook, newPath)
	}

	// The organized copy inherits the source row's SeriesID verbatim; if that
	// series has since been deleted, do not propagate the dangling ref onto a
	// brand-new row (C610).
	database.DropDanglingSeriesRef(orgSvc.db, &newBook, "organizer.copy")

	// Copy book files to the new book with updated paths.
	//
	// The per-file path must come from the SAME planner OrganizeBookDirectory
	// copied with. Until 2026-08-15 this rebuilt it as
	// filepath.Join(newPath, filepath.Base(bf.FilePath)) -- a third, independent
	// derivation that silently kept the source filename. It happened to agree
	// while OrganizeBookDirectory also kept filepath.Base; now that the file
	// naming pattern decides the destination filename, guessing here would write
	// every organized book_file row a path with no file at it.
	// Both halves of this are load-bearing, and until 2026-08-24 neither was.
	//
	// The read error was discarded by an `err == nil` guard and the write error
	// by `_ =`, and BOTH fell through to the version-group handover below, which
	// demotes the ORIGINAL to organized_source and non-primary. So a failure here
	// produced a version group whose PRIMARY row owned no audio while the row that
	// still had the files was marked as the superseded source. Nothing logged, and
	// the function returned success.
	//
	// A zero-length result is NOT a failure: books with no book_file rows are
	// normal here (that is what ensureSingleFileBookFile backfills). Only a read
	// error and a write error abort.
	bookFiles, bfErr := orgSvc.db.GetBookFiles(book.ID)
	if bfErr != nil {
		log.Error("organize: cannot read book files for %s (%s): %v — removing the %d file(s) this organize wrote", book.Title, book.ID, bfErr, len(landing.Created))
		orgSvc.rollbackOrganizedVersion("", landing, log)
		return nil, fmt.Errorf("read book files for %s: %w", book.ID, bfErr)
	}
	if landing.cloneSources != nil {
		// Select only the rows that actually landed, before checking single-file
		// cardinality and pairing listener identities. Never update missing siblings.
		selected := make([]database.BookFile, 0, len(landing.cloneSources))
		for _, bf := range bookFiles {
			if path, ok := landing.cloneSources[bf.ID]; ok && path == bf.FilePath {
				bf.Missing = false // the clone has a verified file, even if the source flag was stale
				selected = append(selected, bf)
			}
		}
		if len(selected) != len(landing.cloneSources) {
			orgSvc.rollbackOrganizedVersion("", landing, log)
			return nil, fmt.Errorf("organize: clone source rows changed for %s", book.ID)
		}
		bookFiles = selected
	}
	// This is a second read of the rows. A directory landing is all or nothing,
	// so rows that changed since the organize was planned fail the version
	// rather than leave it short a file or pointing outside the library; the
	// next run plans the rows as they are then. A clone selects its own rows.
	if isDir && landing.cloneSources == nil {
		if changed := landing.rowsChangedSincePlan(bookFiles); len(changed) > 0 {
			log.Error("organize: %d file row(s) of %s (%s) changed while it was being organized; removing the %d file(s) this organize wrote: %s", len(changed), book.Title, book.ID, len(landing.Created), strings.Join(changed, ", "))
			orgSvc.rollbackOrganizedVersion("", landing, log)
			return nil, fmt.Errorf("organize: %d file row(s) of %s changed while it was being organized (%s); organize it again", len(changed), book.ID, strings.Join(changed, ", "))
		}
	}
	if !isDir && len(bookFiles) > 1 {
		// A single-file landing for a multi-row book would stamp every row
		// with the one path. Nothing here can say which row that path belongs
		// to, so fail closed rather than write rows that are wrong by
		// construction.
		log.Error("organize: %s (%s) has %d book_file rows but landed as a single file at %s — rolling back", book.Title, book.ID, len(bookFiles), newPath)
		orgSvc.rollbackOrganizedVersion("", landing, log)
		return nil, fmt.Errorf("organize: %d book_file rows for %s but a single-file landing at %s", len(bookFiles), book.ID, newPath)
	}
	var newFiles []*database.BookFile
	if len(bookFiles) > 0 {
		newFiles = make([]*database.BookFile, 0, len(bookFiles))
		for _, bf := range bookFiles {
			// A row already flagged missing that this organize did not land
			// names no file, and the copy must not inherit it. Copying it kept
			// its source path on the organized version, so a stale row (on
			// prod, a 2026-04 mangled nested path) followed the book into its
			// new library folder and resurfaced as a live row of the primary.
			// The row stays on the source, which still describes where the file
			// used to be.
			if isDir && bf.Missing {
				if _, landed := landing.Files[bf.FilePath]; !landed {
					log.Info("organize: %q is flagged missing and did not land; leaving its row on the source %s, not copying it to the organized version", bf.FilePath, book.ID)
					continue
				}
			}
			newBF := bf
			newBF.ID = ulid.Make().String()
			newBF.BookID = newBookID
			if isDir && bf.FilePath != "" {
				newBF.FilePath = resolveOrganizedFilePath(bf.FilePath, landing.Files, log)
			} else if !isDir {
				newBF.FilePath = newPath
			}
			if newBF.FilePath != "" {
				newBF.ITunesPath = orgSvc.ComputeITunesPath(newBF.FilePath)
			}
			// `newBF := bf` copies the source row's Duration, so a source row
			// created with 0 (the scanner's new-book path did this until
			// 2026-09-25) handed the 0 to the organized copy, and ABS, which
			// sums book_file durations, showed the book as "0". Fill it here
			// from the NEW path: that is the file this row describes from now
			// on. A single-file book may use book.Duration instead.
			if _, durKnown := newBF.DurationSec(); !durKnown && newBF.FilePath != "" {
				known := bookfileaudio.Known{SingleFileBook: len(bookFiles) == 1}
				if book.Duration != nil {
					known.BookDurationSec = *book.Duration
				}
				bookfileaudio.EnsureDuration(&newBF, known, log)
			}
			newFiles = append(newFiles, &newBF)
		}
	}

	// A directory landing's folder is the copy's path only when the copy is a
	// multi-file book that has the folder to itself (BookPathForFiles).
	if isDir {
		var landed []string
		rows := make([]database.BookFile, 0, len(newFiles))
		onDisk := make(map[string]bool, len(landing.Files))
		for _, p := range landing.Files {
			onDisk[p] = true
		}
		for _, f := range newFiles {
			rows = append(rows, *f)
			if onDisk[f.FilePath] {
				landed = append(landed, f.FilePath)
			}
		}
		if len(landed) > 0 {
			newPath = BookPathForFiles(orgSvc.db, newBookID, landed, rows)
			newBook.FilePath = newPath
		}
	}

	// Membership lock (versionprimary.LockPlannedGroups): the source row's
	// group as `book` carried it when versionGroupID was planned from it
	// (the no-group sentinel when it had none) and versionGroupID, in one
	// acquisition, held from the member read through the copy's CreateBook,
	// its book_file rows and the source row's move, and released before the
	// hand-off below (which takes the group lock itself). The copy's file
	// rows are built (and probed) above, outside the lock. A source row that
	// changed group or vanished since it was read is refused before the copy
	// is created: the copy would join the stale group and the source would
	// stay where the other writer put it.
	plannedGroup := ""
	if book.VersionGroupID != nil {
		plannedGroup = *book.VersionGroupID
	}
	unlockGroups, lockedGroups, lockErr := versionprimary.LockPlannedGroups(orgSvc.db, nil, map[string]string{book.ID: plannedGroup}, versionGroupID)
	if lockErr != nil {
		log.Error("organize: cannot lock the version groups of %s (%s): %v — refusing, removing the %d file(s) this organize wrote",
			book.Title, book.ID, lockErr, len(landing.Created))
		orgSvc.rollbackOrganizedVersion("", landing, log)
		return nil, fmt.Errorf("organize %s: lock version groups: %w", book.ID, lockErr)
	}
	groupsLocked := true
	releaseGroups := func() {
		if groupsLocked {
			groupsLocked = false
			unlockGroups()
		}
	}
	defer releaseGroups()

	if joinedExistingGroup {
		if members, err := orgSvc.db.GetBooksByVersionGroup(versionGroupID); err == nil {
			for i := range members {
				if members[i].ID == book.ID {
					continue // this row is demoted below
				}
				if members[i].IsPrimaryVersion != nil && *members[i].IsPrimaryVersion {
					isPrimary = false
					log.Info("Version group %s already has primary %s; organizing %q as a non-primary version",
						versionGroupID, members[i].ID, book.Title)
					break
				}
			}
		} else {
			log.Error("organize: cannot read version group %s of %s (%s) to check for an existing primary: %v — refusing, removing the %d file(s) this organize wrote",
				versionGroupID, book.Title, book.ID, err, len(landing.Created))
			orgSvc.rollbackOrganizedVersion("", landing, log)
			return nil, fmt.Errorf("read version group %s: %w", versionGroupID, err)
		}
	}

	// The copy is credited exactly as the source is: its ordered credits
	// (positions kept: leaving them out put every credit of the copy at
	// position 0, and a later add-only metadata apply then appended at
	// max+1 = 1 -- the "A @0, B @0, A+B @1" shape found on production on
	// 2026-10-04), or none when it has none. A source the credits backfill's
	// guards hold (the owner's hands-off books, a person-locked author) is
	// credited nobody on purpose, and CreateBook crediting AuthorID would give
	// the copy a credit its source lacks. They are written with the book row,
	// so there is no second write to fail. A read that fails is not "none": the
	// copy is created uncredited, with a warning, and the backfill lists it.
	if authors, err := orgSvc.db.GetBookAuthors(book.ID); err != nil {
		log.Warn("organize: cannot read the author credits of %s (%s), the organized copy is created without any: %v", book.Title, book.ID, err)
		newBook.NoDerivedCredit = true
	} else {
		newBook.InheritCredits(authors)
	}

	var createdBook *database.Book
	var err error
	if followTorrents {
		if orgSvc.relocatingCopies == nil {
			err = ErrRelocatingCopyCreatorNotWired
		} else {
			createdBook, err = orgSvc.relocatingCopies.CreateBookWithRelocation(&newBook, book.ID)
		}
	} else {
		createdBook, err = orgSvc.db.CreateBook(&newBook)
	}
	if err != nil {
		log.Error("Failed to create organized book record for %s: %v — removing the %d file(s) this organize wrote", book.Title, err, len(landing.Created))
		// No row exists yet, so only the on-disk half of the rollback applies.
		orgSvc.rollbackOrganizedVersion("", landing, log)
		return nil, err
	}
	// Import-provenance: CreateBook records an "import" path-change with an empty
	// OldPath for the new organized book. But organize RENAMED/MOVED the file from
	// book.FilePath → newPath, and that source path is known here, so record a
	// second "organize" path-change carrying the real old→new. Without this the
	// change log would only show "Imported — <newPath>" and drop where the file was
	// organized FROM. Mirrors the library_copy convention in
	// metafetch/service_apply.go (CreateBook import marker + explicit old→new).
	if book.FilePath != "" && book.FilePath != newPath {
		if err := orgSvc.db.RecordPathChange(&database.BookPathChange{
			BookID:     createdBook.ID,
			OldPath:    book.FilePath,
			NewPath:    newPath,
			ChangeType: "organize",
		}); err != nil {
			log.Warn("organize: failed to record organize path change for %s: %v", createdBook.ID, err)
		}
	}

	// Mark both the organized copy and the original for rescan
	_ = orgSvc.db.MarkNeedsRescan(createdBook.ID)
	_ = orgSvc.db.MarkNeedsRescan(book.ID)

	if len(newFiles) > 0 {
		// BatchCreateBookFiles rather than a CreateBookFile loop, for two reasons
		// beyond the single aggregate recompute it was written for. It returns an
		// error instead of offering one to discard; and its write is ATOMIC, which
		// is what makes this rollback simple. `newBF := bf` copies
		// ITunesPersistentID wholesale, so every row here stages a PID transfer off
		// the original's file row -- with a per-row loop, a failure at row K would
		// leave rows 1..K-1 having already moved their PID to a row this rollback
		// then deletes, stranding the PID exactly as #2872 fixed. Atomic means a
		// failure transfers no PID at all, so there is nothing to restore.
		bfErr := orgSvc.db.BatchCreateBookFiles(newFiles)
		if errors.Is(bfErr, database.ErrBookFileDurabilityUnknown) {
			// Written and visible; only the fsync failed. Rolling back would
			// clear the new book's authors and then be refused by DeleteBook
			// (the rows exist), leaving a half-undone copy. Keep it.
			log.Error("organize: the %d book file row(s) of the organized copy of %s (%s) were written but their fsync failed (%v): durability unknown; keeping the write, NOT rolling back", len(newFiles), book.Title, book.ID, bfErr)
			bfErr = nil
		}
		if err := bfErr; err != nil {
			log.Error("organize: failed to copy %d book file row(s) to the organized copy of %s (%s): %v — rolling back", len(newFiles), book.Title, book.ID, err)
			orgSvc.rollbackOrganizedVersion(newBookID, landing, log)
			return nil, fmt.Errorf("copy book files for %s: %w", book.ID, err)
		}
	}

	// The copy now exists with its book_file rows, which is the last point a
	// failure rolls it back; the source is about to be demoted and hidden. Move
	// the listener's identity and progress onto the copy NOW, before the
	// demotion (and never before the rollback point: an identity repointed to a
	// copy that is then deleted would be stranded on a deleted row).
	orgSvc.followListenerIdentity(book.ID, createdBook.ID, bookFiles, newFiles, log)
	orgSvc.copyChapters(book.ID, createdBook.ID, len(newFiles) == len(bookFiles), log)

	// Update original book: set version group, mark as non-primary, update state.
	// `book` here is a page-derived (GetAllBooksCore→ToBook, heavy-field-nil)
	// projection, so writing it directly would wipe the original's denormalized
	// Author/Series under a full-fidelity backend (STOREFID W5d-1, #1887).
	// Written through ModifyBook, which sets only the three columns this
	// transition owns on the stored row under the book's write lock — so the
	// heavy fields survive AND a column another writer committed since `book`
	// was paged (the file copy above is slow) is kept, not reverted. NOT via
	// modifyBook itself: its fail-closed skip-on-error would leave the version
	// group with two primaries, which is worse than the rare Author/Series wipe
	// this fallback accepts. So: locked column write on success; if that fails
	// or the row is gone, fall back to the direct state-only write (the
	// pre-fix behavior) so the state transition always lands — fail-OPEN for
	// the state transition, preserve-everything-else-when-possible.
	organizedSourceState := "organized_source"
	transitioned := false
	modified, modifyErr := orgSvc.db.ModifyBook(book.ID, func(b *database.Book) error {
		if g, ok := lockedGroups[b.ID]; ok {
			if err := versionprimary.CheckMembership(b, g); err != nil {
				return err
			}
		}
		b.VersionGroupID = &versionGroupID
		b.IsPrimaryVersion = &isNotPrimary
		b.LibraryState = &organizedSourceState
		return nil
	})
	switch {
	case modifyErr != nil:
		// The locked write itself failed. The pre-fix code only warned on a
		// failed UpdateBook of the hydrated row; keep that shape rather than
		// widening the whole-row fallback to one more error path.
		log.Warn("Failed to update original book %s version group: %v", book.ID, modifyErr)
	case modified == nil:
		// Row not readable under the lock: fall back to the direct
		// state-only write (the pre-fix behavior) so the transition lands.
		fb := *book
		fb.VersionGroupID = &versionGroupID
		fb.IsPrimaryVersion = &isNotPrimary
		fb.LibraryState = &organizedSourceState
		if _, err := orgSvc.db.UpdateBook(book.ID, &fb); err != nil {
			log.Warn("Failed to update original book %s version group: %v", book.ID, err)
		} else {
			transitioned = true
		}
	default:
		transitioned = true
	}
	releaseGroups()
	// The in-memory `book` reflects the transition only once it is stored.
	if transitioned {
		book.VersionGroupID = &versionGroupID
		book.IsPrimaryVersion = &isNotPrimary
		book.LibraryState = &organizedSourceState
	}

	if operationID != "" {
		orgSvc.recordChange(&database.OperationChange{
			ID:          ulid.Make().String(),
			OperationID: operationID,
			BookID:      createdBook.ID,
			ChangeType:  "book_create",
			FieldName:   "organized_version",
			OldValue:    "",
			NewValue:    fmt.Sprintf("version_of:%s path:%s", book.ID, newPath),
		})
		orgSvc.recordChange(&database.OperationChange{
			ID:          ulid.Make().String(),
			OperationID: operationID,
			BookID:      book.ID,
			ChangeType:  "metadata_update",
			FieldName:   "version_group_id",
			OldValue:    "",
			NewValue:    versionGroupID,
		})
	}

	if joinedExistingGroup {
		orgSvc.settlePrimary(versionGroupID, log)
	}

	return createdBook, nil
}

// TriggerAutomaticRescan triggers a background rescan of the library via the v2 registry.
func (orgSvc *Service) TriggerAutomaticRescan(ctx context.Context, log logger.Logger) {
	if libroot.Dir() == "" {
		return
	}
	if orgSvc.ScanEnqueuer == nil {
		log.Warn("ScanEnqueuer not wired; skipping automatic rescan")
		return
	}
	log.Info("Triggering automatic rescan of library path...")
	if err := orgSvc.ScanEnqueuer(ctx); err != nil {
		log.Warn("Failed to enqueue rescan: %s", err.Error())
	} else {
		log.Info("Rescan operation queued successfully")
	}
}
