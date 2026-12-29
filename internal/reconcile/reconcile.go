// file: internal/reconcile/reconcile.go
// guid: c3d4e5f6-a7b8-9c0d-1e2f-3a4b5c6d7e8f

package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/library"
	"github.com/oklog/ulid/v2"
	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/appdirs"
	"github.com/falkcorp/audiobook-organizer/internal/audioguard"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

// pkgLog serves the whole-library passes that take no logger.Logger parameter
// (CleanupVersionGroups, FindBrokenSegmentBooks, MergeNoVGDuplicates,
// AssignOrphanVGs).
var pkgLog = logger.New("reconcile")

// errVGAssignedConcurrently is returned from AssignOrphanVGs' ModifyBook
// callback when the locked re-read shows another writer already assigned a
// version group; ModifyBook writes nothing and hands it back as-is.
var errVGAssignedConcurrently = errors.New("version group assigned concurrently")

// The reconcile package's database surface, grouped by what each part is for.
// Store was a pass-through of four database.* embeds — 115 methods — until
// 2026-08-18; it is now these nine, kept as a composition so the declaration
// stays narrow.
type bookReader interface {
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	GetBooksByVersionGroup(groupID string) ([]database.Book, error)
}

type bookWriter interface {
	// ModifyBook is the locked read-modify-write (database.BookMutator); every
	// book write in this package goes through it, so UpdateBook is not needed.
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	DeleteBook(id string) error
}

// fieldLockReader is what mergeBookMetadataRespectingLocks needs: the merge
// fills the WINNER's empty fields from the loser, and a field the user locked
// blank on the winner must stay blank.
type fieldLockReader interface {
	database.MetadataFieldStateReader
}

type importPathReader interface {
}

// UpdateOperationResultData is deliberately ABSENT: it wrote the run's output
// onto a v1 operations row, which is the thing being retired. Results now go
// through the SaveResultFunc the caller supplies, so this package no longer
// needs to know which operations table exists.
type operationRecorder interface {
	CreateOperationChange(change *database.OperationChange) error
}

// Store is the database dependency for reconcile operations.
type Store interface {
	bookReader
	bookWriter
	importPathReader
	operationRecorder
	fieldLockReader
}

// VersionGroupStore is Store plus the chapter table, for the passes that
// retire or re-flag a version-group member and hand the group's primary on
// through versionprimary (handOffPrimary), whose ranking reads chapters.
// Kept apart from Store so the read-only reconcile passes and their callers
// do not carry it.
type VersionGroupStore interface {
	Store
	database.ChapterReader
	// merge.UserStateReader: the duplicate cleanup refuses to delete a copy a
	// user still has listening state on (merge.UserStateProbe).
	merge.UserStateReader
}

// ReconcileMatch represents a potential match between a broken DB record and an untracked file.
type ReconcileMatch struct {
	BookID     string  `json:"book_id"`
	BookTitle  string  `json:"book_title"`
	OldPath    string  `json:"old_path"`
	NewPath    string  `json:"new_path"`
	MatchType  string  `json:"match_type"` // "hash", "original_hash", "filename"
	Confidence string  `json:"confidence"` // "high", "medium", "low"
	Score      float64 `json:"score"`
}

// ReconcilePreviewResult is the full preview of what reconciliation would do.
type ReconcilePreviewResult struct {
	BrokenRecords  []ReconcileBrokenRecord `json:"broken_records"`
	UntrackedFiles []string                `json:"untracked_files"`
	Matches        []ReconcileMatch        `json:"matches"`
	UnmatchedBooks []ReconcileBrokenRecord `json:"unmatched_books"`
}

// ReconcileBrokenRecord represents a book whose file_path no longer exists on disk.
type ReconcileBrokenRecord struct {
	BookID   string  `json:"book_id"`
	Title    string  `json:"title"`
	FilePath string  `json:"file_path"`
	FileHash *string `json:"file_hash,omitempty"`
}

// ReconcileApplyRequest specifies which matches to apply.
type ReconcileApplyRequest struct {
	Matches []ReconcileApplyItem `json:"matches"`
}

// ReconcileApplyItem is a single match the user confirmed. MatchType is the scan's
// ReconcileMatch.MatchType for it ("hash", "original_hash", "filename"). Only
// "hash" keeps the book's and its file row's hashes; anything else, including an
// item that carries none, clears them (keepsHashes). It is the confirming
// caller's claim about the scan's match: the apply does not re-derive it.
type ReconcileApplyItem struct {
	BookID    string `json:"book_id"`
	NewPath   string `json:"new_path"`
	MatchType string `json:"match_type,omitempty"`
}

// ReconcileApplyResult reports what was done.
type ReconcileApplyResult struct {
	Applied int      `json:"applied"`
	Skipped int      `json:"skipped"`
	Errors  []string `json:"errors,omitempty"`
}

// VersionGroupCleanupResult holds the result of pruning duplicate version groups.
type VersionGroupCleanupResult struct {
	GroupsChecked     int `json:"groups_checked"`
	GroupsCleaned     int `json:"groups_cleaned"`
	DuplicatesRemoved int `json:"duplicates_removed"`
	FilesDeleted      int `json:"files_deleted"`
	// WriteErrors counts is_primary_version writes that failed or found the
	// row gone (until 2026-09-15 those writes discarded their error), and
	// duplicate book rows whose delete failed.
	WriteErrors int `json:"write_errors"`
	// SkippedOwnsFiles counts duplicates left in place because they still own
	// book_file rows: removing them would orphan those rows
	// (database.ErrBookOwnsFiles), and their files are not deleted either.
	SkippedOwnsFiles int `json:"skipped_owns_files"`
	// SkippedHoldsRetired is the part of SkippedOwnsFiles whose rows include a
	// retired version (a book_file row the retire-versions repair keyed under
	// this book): a duplicate holding ONLY retired rows reads as having no
	// files through GetBookFiles, so without this check it would be removed
	// from disk and then refused by the store.
	SkippedHoldsRetired int `json:"skipped_holds_retired"`
	// StateCarried counts duplicates a user had listening state on whose
	// state (progress, positions, bookmarks, ABS identity) was carried to
	// the kept copy before the duplicate was removed
	// (merge.CarryStateBeforeHardDelete). A dry run counts the duplicates
	// an apply would carry and remove. Included in DuplicatesRemoved.
	StateCarried int `json:"state_carried"`
	// SkippedHasUserState counts duplicates left in place because a user's
	// listening state on them could not be carried to the kept copy (the
	// carry is all or nothing, and was put back): removing them would drop
	// it. Their files are not deleted either.
	SkippedHasUserState int `json:"skipped_has_user_state"`
	// StateCheckErrors counts duplicates left in place because whether a
	// user has listening state on them could not be read (fail closed): a
	// state read that failed, a user list that could not be read in full
	// (one undecodable user row), or the re-check right before the delete
	// that could not be made. Counted per duplicate; the rest of the run
	// goes on.
	StateCheckErrors int `json:"state_check_errors"`
	// SkippedKeepNotListed counts duplicates a user has listening state on
	// that were left in place because the kept copy is not a book ABS lists
	// (database.ABSLibraryFilter: the group's primary, organized, not
	// quarantined) after the group's primary hand-off. Carrying the state
	// there would move it off a copy the user may see onto one they cannot.
	// A dry run makes no hand-off, so it tests the kept copy as it is now.
	SkippedKeepNotListed int `json:"skipped_keep_not_listed"`
	// StateReappeared counts duplicates left in place because the re-check
	// made under the merge lock right before the delete found listening
	// state (or an owed state move) on them that the first probe did not.
	StateReappeared int `json:"state_reappeared"`
	// PrimaryHeld counts cleaned groups versionprimary held: no member is an
	// organized library copy with its files present, so nothing was crowned
	// and the group is left for version-group-primary-repair.
	PrimaryHeld int `json:"primary_held"`
	// FilesKeptReferenced counts duplicates whose book row was removed but whose
	// file was kept because a book_file row (live or retired, of any book) still
	// names that path: the file is that row's audio, not the duplicate's.
	// Included in DuplicatesRemoved.
	FilesKeptReferenced int `json:"files_kept_referenced"`
	// FileDeleteErrors counts duplicates whose book row was removed but whose
	// library file could not be: the file is left on disk with no book (a
	// scan finds it again). Included in DuplicatesRemoved.
	FileDeleteErrors int `json:"file_delete_errors"`
	// StateCarriedBookKept counts duplicates whose users' listening state WAS
	// carried to the kept copy and whose book row was then refused by the
	// store (a book_file row from a writer that does not take the merge lock,
	// landing after every check). The state now lives on the kept copy and the
	// duplicate stays, with its file. Also counted in WriteErrors; never in
	// StateCarried or DuplicatesRemoved.
	StateCarriedBookKept int `json:"state_carried_book_kept"`
	// SkippedAudioNotInKept counts duplicates left in place, file and row,
	// because their file is audio the kept copy does not have: it is not byte
	// for byte the kept copy's file. This is the only place in the app that
	// deletes a book for good together with its audio, so being filed in one
	// version group is not proof enough.
	SkippedAudioNotInKept int `json:"skipped_audio_not_in_kept"`
	// PathCheckErrors counts duplicates left in place, file and row, because
	// whether a book_file row names the duplicate's path could not be answered
	// (fail closed): the store has no path lookup, or the lookup is not
	// complete yet (memdb warming up). The next pass asks again.
	PathCheckErrors int `json:"path_check_errors"`
}

// BrokenSegmentResult describes books with missing segment files.
type BrokenSegmentResult struct {
	BooksChecked    int `json:"books_checked"`
	BrokenBooks     int `json:"broken_books"`
	MarkedForReview int `json:"marked_for_review"`
	// KeptWithAudio counts broken books reported but not marked: marking
	// soft-deletes, and a book missing some of its files still has the rest.
	KeptWithAudio int                  `json:"kept_with_audio"`
	Details       []BrokenSegmentEntry `json:"details"`
}

// BrokenSegmentEntry describes one book with missing segment files.
type BrokenSegmentEntry struct {
	BookID          string   `json:"book_id"`
	Title           string   `json:"title"`
	FilePath        string   `json:"file_path"`
	TotalSegments   int      `json:"total_segments"`
	MissingSegments int      `json:"missing_segments"`
	MissingPaths    []string `json:"missing_paths"`
	// KeptReason says why the book is only reported and not marked for
	// deletion: it still has audio on disk, or that could not be told.
	KeptReason string `json:"kept_reason,omitempty"`
}

// MergeDuplicatesResult describes the outcome of merging no-VG duplicates into existing version groups.
type MergeDuplicatesResult struct {
	TotalNoVG        int `json:"total_no_vg"`
	MatchedToVG      int `json:"matched_to_vg"`
	SelfDuplicates   int `json:"self_duplicates"`
	MetadataMerged   int `json:"metadata_merged"`
	SoftDeleted      int `json:"soft_deleted"`
	RemainingOrphans int `json:"remaining_orphans"`
	// HeldDifferentAudio counts matches left alone because the kept book does
	// not hold their audio: another recording, not a copy.
	HeldDifferentAudio int                   `json:"held_different_audio"`
	Errors             int                   `json:"errors"`
	Details            []MergeDuplicateEntry `json:"details,omitempty"`
}

// MergeDuplicateEntry describes one merge action.
type MergeDuplicateEntry struct {
	DuplicateID  string   `json:"duplicate_id"`
	PrimaryID    string   `json:"primary_id"`
	Title        string   `json:"title"`
	FieldsMerged []string `json:"fields_merged,omitempty"`
	Action       string   `json:"action"`
	Reason       string   `json:"reason,omitempty"`
}

// AssignVGResult holds the result of assigning version groups to orphan library books.
type AssignVGResult struct {
	TotalChecked int `json:"total_checked"`
	Assigned     int `json:"assigned"`
	AlreadyHasVG int `json:"already_has_vg"`
	NotInLibrary int `json:"not_in_library"`
	Errors       int `json:"errors"`
	// SkippedConcurrentAssignment counts books that already had a
	// VersionGroupID by the time this worker re-fetched the full record —
	// i.e. another concurrent process (a sibling worker, a regroup apply, or
	// a merge) assigned one between the initial orphan scan and the
	// fetch-full/write-back. These are intentionally left untouched.
	SkippedConcurrentAssignment int `json:"skipped_concurrent_assignment"`
	// SkippedRetired counts books trashed or merged into another book since the
	// scan. They are left as they are.
	SkippedRetired int `json:"skipped_retired"`
}

// SaveResultFunc persists a run's output payload.
//
// It replaces a store method that wrote onto the v1 operations row. Taking a
// callback rather than an id-plus-store means this package never names an
// operations table at all: the caller already holds a reporter that knows where
// its own results go, so nothing here has to be told twice.
//
// Errors are RETURNED, not swallowed. The payload IS the operation's output —
// a scan whose preview never landed reads to the next caller as a scan that
// found nothing.
type SaveResultFunc func(payload any) error

// ScanHooks carries the signals a long reconcile scan sends to whoever runs it.
//
// The scan is one op on the registry's 5-minute silence watchdog, and it has
// stretches that make no progress report of their own: the directory walk over
// the library, import and iTunes trees, and the title-in-filename match, which
// compares every broken record against every untracked file. Heartbeat is how
// those stretches stay visibly alive.
type ScanHooks struct {
	// Heartbeat stamps the run's liveness clock without touching the progress
	// bar. It is called per walked entry, per stat, per hashed file and per
	// matched record, from several goroutines at once, so it must be cheap and
	// safe for concurrent use. nil is allowed.
	Heartbeat func()
}

func (h ScanHooks) beat() {
	if h.Heartbeat != nil {
		h.Heartbeat()
	}
}

// RunReconcileScan builds the reconcile preview and persists it through
// saveResult. ctx is honored at every phase boundary and inside each phase's
// per-item loop; a canceled scan returns an error wrapping ctx.Err() and saves
// nothing, so a partial preview is never mistaken for a finished one.
//
// Errors are returned bare (they already say what failed); the caller adds its
// own context, so a failure is not announced twice.
func RunReconcileScan(ctx context.Context, store Store, saveResult SaveResultFunc, progress operations.ProgressReporter, hooks ScanHooks) error {
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	result, err := BuildReconcilePreviewCtx(ctx, store, operations.LoggerFromReporter(progress), hooks)
	if err != nil {
		return err
	}
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("failed to marshal scan results: %w", err)
	}
	if err := saveResult(json.RawMessage(resultJSON)); err != nil {
		return fmt.Errorf("failed to store scan results: %w", err)
	}
	return nil
}

// cpuPoolLimit is the size of the bounded worker pools that run per-item,
// CPU- or syscall-bound library work (stat, hash, shard) across all cores. Every
// such pool in this package takes its errgroup limit from here so the limit has
// one definition, and the tests that bound "work started after cancel" by the
// pool size read the same value.
func cpuPoolLimit() int { return max(runtime.NumCPU(), 1) }

// hashFilesConcurrent computes a segment hash for every file across a bounded
// worker pool (runtime.NumCPU()) and returns a hash→path index. This replaces a
// former single-core loop that hashed potentially thousands of on-disk files
// serially (a CLAUDE.md concurrency-mandate hotspot). ComputeSegmentFileHash
// opens its own file and shares no state, so it is safe to call concurrently.
//
// Behaviour is preserved exactly: each file hashes into its own index-ordered
// slot and the map is folded serially afterwards, so on a hash collision the
// highest-indexed file still wins (as the sequential map-build did). Files that
// fail to hash are skipped. report, if non-nil, is called ~every 100 files with
// the running completed count. ctx stops the pool from starting further hashes
// once canceled; the caller must check ctx.Err() before trusting the partial
// index. hooks.Heartbeat is stamped per file.
func hashFilesConcurrent(ctx context.Context, files []string, report func(done int), hooks ScanHooks) map[string]string {
	hashes := make([]string, len(files))
	var done atomic.Int64
	var g errgroup.Group
	g.SetLimit(cpuPoolLimit())
	for i, fp := range files {
		g.Go(func() error {
			if ctx.Err() != nil {
				return nil
			}
			hooks.beat()
			if h, err := scanner.ComputeSegmentFileHash(fp); err == nil {
				hashes[i] = h // sha256 hex is never empty; "" == unhashed
			}
			if n := done.Add(1); report != nil && n%100 == 0 {
				report(int(n))
			}
			return nil
		})
	}
	_ = g.Wait() // per-file hash errors are skipped, matching prior behaviour

	idx := make(map[string]string, len(files))
	for i, h := range hashes {
		if h != "" {
			idx[h] = files[i]
		}
	}
	return idx
}

// BuildReconcilePreviewCtx builds the full reconciliation preview with progress
// reporting for background operations. log may be nil. A canceled ctx stops the
// build at the next check and returns an error wrapping ctx.Err().
func BuildReconcilePreviewCtx(ctx context.Context, store Store, log logger.Logger, hooks ScanHooks) (*ReconcilePreviewResult, error) {
	canceled := func(phase string) error {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("reconcile scan canceled %s: %w", phase, err)
		}
		return nil
	}
	if err := canceled("before start"); err != nil {
		return nil, err
	}
	if log == nil {
		log = logger.New("reconcile")
	}
	report := func(current, total int, msg string) {
		if total <= 0 {
			log.UpdateProgress(current, total, msg)
			return
		}
		pct := float64(current) * 100.0 / float64(total)
		var pctStr string
		if total >= 100 {
			pctStr = fmt.Sprintf("%.2f%%", pct)
		} else {
			pctStr = fmt.Sprintf("%.0f%%", pct)
		}
		log.UpdateProgress(current, total, fmt.Sprintf("%s (%s)", msg, pctStr))
	}
	logMsg := func(level, msg string) {
		switch level {
		case "info":
			log.Info("reconcile: %s", msg)
		case "warn":
			log.Warn("reconcile: %s", msg)
		case "error":
			log.Error("reconcile: %s", msg)
		default:
			log.Debug("reconcile: %s", msg)
		}
	}

	result := &ReconcilePreviewResult{
		BrokenRecords:  []ReconcileBrokenRecord{},
		UntrackedFiles: []string{},
		Matches:        []ReconcileMatch{},
		UnmatchedBooks: []ReconcileBrokenRecord{},
	}

	// Step 1: Find broken DB records
	report(0, 1, "Loading all books from database...")
	books, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to list books: %w", err)
	}
	logMsg("info", fmt.Sprintf("Loaded %d books from database", len(books)))

	// Build set of all known file paths for quick lookup
	knownPaths := make(map[string]bool, len(books))
	var brokenBooks []database.BookCore

	totalBooks := len(books)
	if totalBooks == 0 {
		report(1, 1, "No books in database — nothing to reconcile")
		return result, nil
	}
	report(0, totalBooks, fmt.Sprintf("Checking file paths for %d books...", totalBooks))
	// knownPaths is a cheap in-memory set build with no I/O, so keep it serial.
	for i := range books {
		if books[i].FilePath != "" {
			knownPaths[books[i].FilePath] = true
		}
	}
	// The per-book os.Stat is the expensive part — on whole-library scans over
	// network/ZFS storage a serial loop of tens of thousands of stat syscalls is
	// a CLAUDE.md concurrency-mandate hotspot (twin of hashFilesConcurrent, added
	// in #1960). Run the stats across a bounded worker pool, recording each
	// result into its own index slot so the ordered brokenBooks / BrokenRecords
	// fold below is byte-for-byte identical to the former sequential build. Books
	// with an empty FilePath were skipped before (never broken); brokenFlag stays
	// false for them.
	brokenFlag := make([]bool, len(books))
	var statDone atomic.Int64
	var g errgroup.Group
	g.SetLimit(cpuPoolLimit())
	for i := range books {
		if books[i].FilePath == "" {
			continue
		}
		g.Go(func() error {
			if ctx.Err() != nil {
				return nil
			}
			hooks.beat()
			if _, err := os.Stat(books[i].FilePath); err != nil {
				brokenFlag[i] = true
			}
			if n := statDone.Add(1); n%1000 == 0 {
				report(int(n), totalBooks, fmt.Sprintf("Checked %d/%d book paths", n, totalBooks))
			}
			return nil
		})
	}
	_ = g.Wait() // os.Stat errors are the signal (broken), never fatal here
	// A canceled pool skipped stats, leaving their brokenFlag false: without this
	// the unchecked tail would read as "all valid" instead of "not checked".
	if err := canceled("while checking book paths"); err != nil {
		return nil, err
	}

	for i := range books {
		if brokenFlag[i] {
			brokenBooks = append(brokenBooks, books[i])
			result.BrokenRecords = append(result.BrokenRecords, ReconcileBrokenRecord{
				BookID:   books[i].ID,
				Title:    books[i].Title,
				FilePath: books[i].FilePath,
				FileHash: books[i].FileHash,
			})
		}
	}
	report(totalBooks, totalBooks, fmt.Sprintf("Checked %d/%d book paths (%d broken)", totalBooks, totalBooks, len(brokenBooks)))

	logMsg("info", fmt.Sprintf("Found %d broken records out of %d books", len(brokenBooks), len(books)))

	if len(brokenBooks) == 0 {
		report(1, 1, fmt.Sprintf("All %d books have valid file paths", len(books)))
		return result, nil
	}

	// Step 2: Scan directories for untracked audio files
	report(0, 1, "Scanning directories for untracked audio files...")
	logMsg("info", "Scanning library, import paths, and iTunes directories for untracked files")
	untrackedFiles, err := FindUntrackedFiles(ctx, store, knownPaths, hooks)
	if err != nil {
		return nil, fmt.Errorf("failed to scan for untracked files: %w", err)
	}
	result.UntrackedFiles = untrackedFiles
	logMsg("info", fmt.Sprintf("Found %d untracked audio files on disk", len(untrackedFiles)))

	if len(untrackedFiles) == 0 {
		result.UnmatchedBooks = result.BrokenRecords
		report(1, 1, fmt.Sprintf("No untracked files found. %d broken records remain unmatched.", len(brokenBooks)))
		return result, nil
	}

	// Step 3: Hash untracked files for matching
	totalUntracked := len(untrackedFiles)
	report(0, totalUntracked, fmt.Sprintf("Hashing %d untracked files...", totalUntracked))
	hashIndex := hashFilesConcurrent(ctx, untrackedFiles, func(done int) {
		report(done, totalUntracked, fmt.Sprintf("Hashed %d/%d untracked files", done, totalUntracked))
	}, hooks)
	// Checked before anything is reported or matched: a canceled pool skipped
	// files, so "Hashed N/N" and "Computed hashes" would describe work that did
	// not happen, and hashIndex is partial -- it reads as "nothing matched".
	if err := canceled("while hashing untracked files"); err != nil {
		return nil, err
	}
	report(totalUntracked, totalUntracked, fmt.Sprintf("Hashed %d/%d untracked files", totalUntracked, totalUntracked))
	logMsg("info", fmt.Sprintf("Computed hashes for %d untracked files", len(hashIndex)))

	matchedBooks := make(map[string]bool)
	matchedFiles := make(map[string]bool)

	// Step 3a: Match by file hash
	totalBroken := len(brokenBooks)
	report(0, totalBroken, fmt.Sprintf("Matching %d broken records by file hash...", totalBroken))
	for _, book := range brokenBooks {
		if book.FileHash != nil && *book.FileHash != "" {
			if fp, ok := hashIndex[*book.FileHash]; ok && !matchedFiles[fp] {
				result.Matches = append(result.Matches, ReconcileMatch{
					BookID:     book.ID,
					BookTitle:  book.Title,
					OldPath:    book.FilePath,
					NewPath:    fp,
					MatchType:  matchTypeHash,
					Confidence: "high",
					Score:      1.0,
				})
				matchedBooks[book.ID] = true
				matchedFiles[fp] = true
			}
		}
	}

	// Step 3b: Match by original_file_hash
	for _, book := range brokenBooks {
		if matchedBooks[book.ID] {
			continue
		}
		if book.OriginalFileHash != nil && *book.OriginalFileHash != "" {
			if fp, ok := hashIndex[*book.OriginalFileHash]; ok && !matchedFiles[fp] {
				result.Matches = append(result.Matches, ReconcileMatch{
					BookID:     book.ID,
					BookTitle:  book.Title,
					OldPath:    book.FilePath,
					NewPath:    fp,
					MatchType:  matchTypeOriginalHash,
					Confidence: "high",
					Score:      0.95,
				})
				matchedBooks[book.ID] = true
				matchedFiles[fp] = true
			}
		}
	}
	logMsg("info", fmt.Sprintf("Hash matching found %d matches", len(result.Matches)))

	// Step 4: Match by filename pattern
	report(0, totalBroken, fmt.Sprintf("Matching %d broken records by filename patterns...", totalBroken))
	// Each untracked basename is normalized exactly once, here, and the result is
	// reused by the index below and by the title match, which compares every
	// broken record against every file. normalizedBases[i] belongs to
	// untrackedFiles[i]; the title match still walks untrackedFiles in order, so
	// the first containing file wins exactly as before.
	normalizedBases := make([]string, len(untrackedFiles))
	for i, fp := range untrackedFiles {
		normalizedBases[i] = NormalizeFilename(filepath.Base(fp))
	}
	filenameIndex := make(map[string][]string)
	for i, fp := range untrackedFiles {
		if matchedFiles[fp] {
			continue
		}
		filenameIndex[normalizedBases[i]] = append(filenameIndex[normalizedBases[i]], fp)
	}

	for _, book := range brokenBooks {
		if matchedBooks[book.ID] {
			continue
		}
		bookBase := NormalizeFilename(filepath.Base(book.FilePath))
		if candidates, ok := filenameIndex[bookBase]; ok && len(candidates) > 0 {
			for _, fp := range candidates {
				if !matchedFiles[fp] {
					result.Matches = append(result.Matches, ReconcileMatch{
						BookID:     book.ID,
						BookTitle:  book.Title,
						OldPath:    book.FilePath,
						NewPath:    fp,
						MatchType:  matchTypeFilename,
						Confidence: "low",
						Score:      0.5,
					})
					matchedBooks[book.ID] = true
					matchedFiles[fp] = true
					break
				}
			}
		}
	}

	// Step 4b: Try matching by title contained in filename
	report(0, totalBroken, fmt.Sprintf("Matching %d broken records by title in filename...", totalBroken))
	// Every broken record is compared against every untracked file here, so this
	// is the longest phase that reports nothing of its own: one beat and one
	// cancel check per record.
	for _, book := range brokenBooks {
		if err := canceled("while matching titles"); err != nil {
			return nil, err
		}
		hooks.beat()
		if matchedBooks[book.ID] {
			continue
		}
		normalizedTitle := NormalizeFilename(book.Title)
		if normalizedTitle == "" {
			continue
		}
		for i, fp := range untrackedFiles {
			if matchedFiles[fp] {
				continue
			}
			normalizedBase := normalizedBases[i]
			if strings.Contains(normalizedBase, normalizedTitle) ||
				strings.Contains(normalizedTitle, normalizedBase) {
				result.Matches = append(result.Matches, ReconcileMatch{
					BookID:     book.ID,
					BookTitle:  book.Title,
					OldPath:    book.FilePath,
					NewPath:    fp,
					MatchType:  matchTypeFilename,
					Confidence: "low",
					Score:      0.3,
				})
				matchedBooks[book.ID] = true
				matchedFiles[fp] = true
				break
			}
		}
	}

	// Collect unmatched books
	for _, book := range brokenBooks {
		if !matchedBooks[book.ID] {
			result.UnmatchedBooks = append(result.UnmatchedBooks, ReconcileBrokenRecord{
				BookID:   book.ID,
				Title:    book.Title,
				FilePath: book.FilePath,
				FileHash: book.FileHash,
			})
		}
	}

	summary := fmt.Sprintf("Scan complete: %d matches (%d hash, %d filename), %d unmatched out of %d broken",
		len(result.Matches),
		CountMatchType(result.Matches, "hash")+CountMatchType(result.Matches, "original_hash"),
		CountMatchType(result.Matches, "filename"),
		len(result.UnmatchedBooks),
		len(brokenBooks))
	logMsg("info", summary)
	report(totalBroken, totalBroken, summary)

	return result, nil
}

// FindUntrackedFiles walks directories in priority order (library root first,
// then import paths, then iTunes paths), collecting audio files not in the DB.
// The walk is the longest silent stretch of a reconcile scan on network or ZFS
// storage, so it stamps hooks.Heartbeat per entry and stops with ctx.Err() as
// soon as ctx is canceled.
func FindUntrackedFiles(ctx context.Context, store Store, knownPaths map[string]bool, hooks ScanHooks) ([]string, error) {
	var dirs []string

	// Priority 1: Library root (our organized folder — always preferred)
	if libroot.Dir() != "" {
		dirs = append(dirs, libroot.Dir())
	}

	// Priority 2: Import paths
	importPaths, err := roots.Installed().List(context.Background())
	if err != nil {
		slog.Warn("reconcile failed to get import paths", "err", err)
	} else {
		for _, ip := range importPaths {
			if ip.Enabled {
				dirs = append(dirs, ip.Path)
			}
		}
	}

	// Priority 3: iTunes library paths (lowest priority — never modify these)
	if config.AppConfig.ITunes.LibraryReadPath != "" {
		itunesMedia := filepath.Dir(config.AppConfig.ITunes.LibraryReadPath)
		// Walk up to find the iTunes Media/Audiobooks folder
		if sp, err := library.Join(itunesMedia, "iTunes Media", "Audiobooks"); err == nil {
			audiobooks := sp.String()
			if _, err := os.Stat(audiobooks); err == nil {
				dirs = append(dirs, audiobooks)
			}
		}
	}

	if len(dirs) == 0 {
		return nil, nil
	}

	// Configured extensions with the compiled-in fallback. This block used to
	// spell out that fallback inline — it is the precedent the rest of this
	// change generalises — and it read config.AppConfig without the lock.
	extSet := config.SupportedExtensionSet()

	var untracked []string
	seen := make(map[string]bool)
	// dirs[0] is the library root (see above), inside which the application
	// keeps a backup directory and an OpenLibrary dump directory. Untracked
	// files found here become IMPORT CANDIDATES, so an audio file archived
	// into a backup tree would be offered for import as a new book. The
	// extension filter below is what happens to stop that today -- a naming
	// coincidence, not a control.
	app := appdirs.Current()

	for _, dir := range dirs {
		if _, err := os.Stat(dir); err != nil {
			slog.Warn("reconcile directory does not exist", "dir", dir)
			continue
		}
		err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			hooks.beat()
			if err != nil {
				return nil // skip errors
			}
			if info.IsDir() {
				// Each entry in dirs is walked as its own root, so an app dir
				// equal to (or containing) one leaves that tree fully walked.
				if pathutil.ShouldSkipDir(dir, path, app) {
					return filepath.SkipDir
				}
				return nil
			}
			ext := strings.ToLower(filepath.Ext(path))
			if !extSet[ext] {
				return nil
			}
			absPath, _ := filepath.Abs(path)
			if absPath == "" {
				absPath = path
			}
			if !knownPaths[absPath] && !knownPaths[path] && !seen[absPath] {
				untracked = append(untracked, absPath)
				seen[absPath] = true
			}
			return nil
		})
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		if err != nil {
			slog.Warn("reconcile error walking", "dir", dir, "err", err)
		}
	}

	return untracked, nil
}

// ExecuteReconcile applies confirmed matches: points each book, and the book_file
// row at its old path, at the matched file, and records OperationChanges. Nothing
// moves on disk and no row is deleted.
//
// Per match (applyMatch), in this order: read and check everything with no write
// (the book is not in the trash, the matched path is a regular file, planFileRow
// finds exactly one row to repoint), journal the book's path change, the hash
// clears of a match that does not prove the content (keepsHashes) and the row's
// repoint, repoint the row, then write the book's path. A refusal before the
// first journal row leaves the match untouched. If a later step fails, the match
// is taken back: the row is put back when it had moved, and the journal rows are
// voided when the book is confirmed not to hold the matched path, so a revert of
// this operation cannot act on a write that never landed. A rollback that itself
// fails is reported by name in the result's errors, and nothing is voided (the
// row is at the matched file while the book is at the old path; a rerun of the
// match finishes it, and journals the row's repoint again so the rerun reverts on
// its own, and hands the earlier operation's rows over so reverting THAT
// operation no longer undoes the rerun). A match that is skipped or fails is
// never counted as applied. A rerun needs the journal: a stranded match whose
// journal cannot be read is refused with nothing written, because finishing it
// without the twin and the hand-off would not be revertible on its own.
//
// A match that LANDED can still leave something undone, and then it is applied
// AND named in the result's errors (so the operation ends with an error and the
// operator sees it): the hand-off to an earlier operation that could not be made
// (reverting that operation alone is then unsafe), or journal rows for a write
// another writer made that could not be voided.
//
// CRASH RESIDUAL. All of the above covers failures the process survives. The
// journal rows are written BEFORE the writes they describe, and a process that
// dies between them (or is killed mid-apply) leaves live rows for writes that
// never landed; nothing voids them, because reconcile.apply is ResumeDrop (no
// run picks the match up again). Such an operation can still be reverted, and a
// revert reads the values of a LATER, successful apply of the same match as
// current and undoes it: apply, crash, apply again, revert the crashed operation.
// Finishing a stranded match closes this for that state only (the hand-off); a
// crash before any write leaves rows nothing hands over. Closing it needs the
// journal rows and the writes to land together, or a startup sweep that voids the
// rows of a dropped reconcile.apply whose values are not current (todo.d,
// RECONCILE-APPLY-CRASH-RESIDUAL).
func ExecuteReconcile(ctx context.Context, store Store, operationID string, saveResult SaveResultFunc, matches []ReconcileApplyItem, log logger.Logger) error {
	result := &ReconcileApplyResult{
		Errors: []string{},
	}

	total := len(matches)
	fmtPct := func(cur, tot int) string {
		if tot <= 0 {
			return "0%"
		}
		pct := float64(cur) * 100.0 / float64(tot)
		if tot >= 100 {
			return fmt.Sprintf("%.2f%%", pct)
		}
		return fmt.Sprintf("%.0f%%", pct)
	}
	if total == 0 {
		log.UpdateProgress(0, 1, "Reconciliation starting: 0 matches to apply")
		log.UpdateProgress(1, 1, "Reconciliation complete: 0 applied, 0 skipped (100%)")
		resultJSON, _ := json.Marshal(result)
		// Mid-run progress snapshot. Unlike the final write below this one is
		// advisory — the run continues either way — but a failure still gets
		// logged rather than dropped on the floor.
		if serr := saveResult(json.RawMessage(resultJSON)); serr != nil {
			log.Warn("reconcile: failed to persist interim result: %v", serr)
		}
		return nil
	}
	log.UpdateProgress(0, total, fmt.Sprintf("Reconciliation starting: 0/%d (0%%)", total))
	for i, m := range matches {
		if log.IsCanceled() {
			break
		}

		log.UpdateProgress(i+1, total, fmt.Sprintf("Updating %d/%d (%s) %s", i+1, total, fmtPct(i+1, total), m.BookID))

		// The match's book is locked (internal/booklock) before applyMatch
		// reads it and held until its last write: the one book row (and its
		// book_file rows) a match repoints. books.reconcile.apply declares
		// PerItem(books) on this. A book gone by now (merged or deleted
		// since the scan matched it) is a skip, not an error.
		release, lerr := booklock.Hold(ctx, m.BookID)
		if lerr != nil {
			if ctx.Err() != nil {
				break
			}
			result.Errors = append(result.Errors, fmt.Sprintf("book %s: not locked, not applied: %v", m.BookID, lerr))
			result.Skipped++
			continue
		}
		if cur, gerr := store.GetBookByID(m.BookID); gerr == nil && cur == nil {
			release()
			log.Info("Book %s no longer exists: match skipped", m.BookID)
			result.Skipped++
			continue
		}

		// One match, whole or not at all (applyMatch): a match that fails is
		// reported and counted as skipped, never applied.
		msg, warnings := applyMatch(store, operationID, m, log)
		release()
		// A match that landed can still leave something the operator must know
		// (applyMatch): its lines go to the errors and the match stays applied.
		result.Errors = append(result.Errors, warnings...)
		if msg != "" {
			result.Errors = append(result.Errors, msg)
			result.Skipped++
			continue
		}
		result.Applied++
	}

	// Store result data on the operation
	resultJSON, _ := json.Marshal(result)
	if serr := saveResult(json.RawMessage(resultJSON)); serr != nil {
		return fmt.Errorf("reconcile: persist result: %w", serr)
	}
	log.UpdateProgress(total, total, fmt.Sprintf("Reconciliation complete: %d/%d processed (%s) — %d applied, %d skipped", total, total, fmtPct(total, total), result.Applied, result.Skipped))

	if len(result.Errors) > 0 {
		for _, e := range result.Errors {
			log.Error("%s", e)
		}
		return fmt.Errorf("completed with %d errors: %s", len(result.Errors), result.Errors[0])
	}
	return nil
}

// NormalizeFilename strips extension, lowercases, and removes non-alphanumeric chars for comparison.
func NormalizeFilename(name string) string {
	// Strip extension
	ext := filepath.Ext(name)
	if ext != "" {
		name = name[:len(name)-len(ext)]
	}
	name = strings.ToLower(name)
	// Replace common separators with space
	name = strings.NewReplacer("-", " ", "_", " ", ".", " ").Replace(name)
	// Remove extra whitespace
	parts := strings.Fields(name)
	return strings.Join(parts, " ")
}

// CountMatchType counts matches of a given type.
func CountMatchType(matches []ReconcileMatch, matchType string) int {
	n := 0
	for _, m := range matches {
		if m.MatchType == matchType {
			n++
		}
	}
	return n
}

// CleanupDuplicateVersionGroups finds version groups with more than 2 members
// (1 original + 1 organized) and removes the extra organized copies that were
// created by the organize-reprocessing bug.
func CleanupDuplicateVersionGroups(store VersionGroupStore, rootDir string, dryRun bool) (*VersionGroupCleanupResult, error) {
	result := &VersionGroupCleanupResult{}
	var stateProbe *merge.UserStateProbe
	var probeErr error
	// um re-checks and moves users' state under the merge lock at each
	// delete. nil (a store that cannot) keeps every duplicate.
	um, _ := database.AsCapability[merge.UserProgressMerger](store)

	// Fetch all books and group by version_group_id. Core-typed: grouping and
	// dup-selection only need ID/FilePath/VersionGroupID, all Core-safe fields.
	versionGroups := make(map[string][]database.BookCore)
	booksForGroups, err := loadAllBooksCore(store)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch books: %w", err)
	}
	for _, b := range booksForGroups {
		if b.VersionGroupID != nil && *b.VersionGroupID != "" {
			versionGroups[*b.VersionGroupID] = append(versionGroups[*b.VersionGroupID], b)
		}
	}

	for groupID, members := range versionGroups {
		result.GroupsChecked++
		if len(members) <= 2 {
			continue // normal: 1 original + 1 organized
		}

		// Only the organized copies (in library) are pruning candidates. The
		// originals outside the library used to be collected here so they
		// could be demoted by hand; EnsureSinglePrimary below now owns the
		// group's primary flag, so they need no list of their own.
		var libraryCopies []database.BookCore
		for _, m := range members {
			if rootDir != "" && pathutil.IsWithin(m.FilePath, rootDir) {
				libraryCopies = append(libraryCopies, m)
			}
		}

		if len(libraryCopies) <= 1 {
			continue // only one library copy, nothing to prune
		}

		// Keep the oldest library copy (first created = lowest ULID), remove the rest
		// Sort by ID (ULIDs sort chronologically)
		keepIdx := 0
		for i := 1; i < len(libraryCopies); i++ {
			if libraryCopies[i].ID < libraryCopies[keepIdx].ID {
				keepIdx = i
			}
		}

		result.GroupsCleaned++
		var stateful []database.BookCore
		// removed: duplicates a dry run counts as removed, left out of its
		// projection of the hand-off (keepListed).
		removed := map[string]bool{}
		audioOf := map[string]keptAudio{}
		for i, dup := range libraryCopies {
			if i == keepIdx {
				continue
			}

			// Never remove a duplicate that still owns book_file rows, and
			// decide that BEFORE touching the disk. DeleteBook refuses such a
			// book (database.ErrBookOwnsFiles) because it never deletes the
			// rows, so the old order — os.Remove the file, then DeleteBook —
			// would now delete the audio and keep a book whose rows name a
			// file that is gone. Before the guard it deleted both and orphaned
			// the rows. Fail closed on a read error. Checked in dry runs too,
			// so the preview counts what an apply would really remove.
			//
			// The rows are read INCLUDING retired ones: GetBookFiles skips them, so
			// a duplicate that is the holder of retired versions and nothing else
			// would look empty here, lose its file to os.Remove, and then be
			// refused by DeleteBook (which counts every row key). It is kept and
			// reported (SkippedHoldsRetired) instead of failing after the damage.
			owned, ownErr := database.BookFilesIncludingRetired(store, dup.ID)
			if ownErr != nil || len(owned) > 0 {
				retired := 0
				for i := range owned {
					if owned[i].Retired {
						retired++
					}
				}
				pkgLog.Warn("version-group cleanup keeping duplicate %s of group %s: it still owns %d book_file row(s), %d of them retired versions (read error: %v)",
					logger.SanitizeLogValue(dup.ID), logger.SanitizeLogValue(groupID), len(owned), retired, ownErr)
				result.SkippedOwnsFiles++
				if retired > 0 {
					result.SkippedHoldsRetired++
				}
				continue
			}
			// The duplicate's file goes with it, so the kept copy must hold
			// the same audio. Compared here, outside the merge lock (it reads
			// both files through); removeDuplicate checks under the lock that
			// neither file has changed since. Dry runs compare too.
			audio, audioErr := compareWithKept(store, dup.FilePath, libraryCopies[keepIdx].FilePath)
			if audioErr != nil {
				pkgLog.Warn("version-group cleanup keeping duplicate %s of group %s and its file: %v",
					logger.SanitizeLogValue(dup.ID), logger.SanitizeLogValue(groupID), audioErr)
				if errors.Is(audioErr, errAudioNotInKept) {
					result.SkippedAudioNotInKept++
				} else {
					result.PathCheckErrors++
				}
				continue
			}
			audioOf[dup.ID] = audio
			// A duplicate a user has listening state on is a hard delete
			// that would drop that state, so the state is carried to the
			// kept copy first, all or nothing; a carry that does not fully
			// land is put back and the duplicate kept. Same point (before
			// the disk), same fail-closed rule: a state read that fails
			// keeps the duplicate. Users are listed once per pass; a list
			// that cannot be read fails each duplicate closed, not the run.
			if stateProbe == nil && probeErr == nil {
				if stateProbe, probeErr = merge.NewUserStateProbe(store); probeErr != nil {
					pkgLog.Warn("version-group cleanup: cannot list users to check their listening state; every duplicate is kept: %v", probeErr)
				}
			}
			if probeErr != nil {
				result.StateCheckErrors++
				continue
			}
			hasState, stateErr := stateProbe.Has(dup.ID)
			if stateErr != nil {
				pkgLog.Warn("version-group cleanup keeping duplicate %s of group %s: could not read its users' listening state: %v",
					logger.SanitizeLogValue(dup.ID), logger.SanitizeLogValue(groupID), stateErr)
				result.StateCheckErrors++
				continue
			}
			if hasState {
				// Carried after the group's primary hand-off below, and only
				// onto a kept copy ABS lists then.
				stateful = append(stateful, dup)
				continue
			}

			if dryRun {
				result.DuplicatesRemoved++
				removed[dup.ID] = true
				continue
			}
			removeDuplicate(store, um, "", dup, audioOf[dup.ID], groupID, rootDir, result)
		}

		// Hand the group's primary on with the shared rule. Until 2026-09-24
		// this crowned the oldest library copy and demoted the originals by
		// hand: a kept copy with no files was crowned all the same, and a
		// duplicate kept because it still owns files kept its own flag, so the
		// group could end with two primaries or with one ABS cannot show.
		// EnsureSinglePrimary keeps a healthy incumbent, else elects, and
		// holds (writes nothing) when no member is eligible.
		if !dryRun {
			res, herr := handOffPrimary(store, groupID, rootDir)
			switch {
			case herr != nil:
				result.WriteErrors++
			case res.Outcome == versionprimary.OutcomeHeld:
				result.PrimaryHeld++
			}
		}

		// Duplicates a user has listening state on. Their state goes to the
		// kept copy only when that copy is a book ABS lists after the
		// hand-off: keepIdx is the oldest library copy, which can be
		// quarantined, not organized or not the primary (the duplicate may
		// be the primary ABS shows), and carrying onto it would move the
		// user's state off a copy they can see onto one they cannot. This
		// check is the dry run's answer and an apply's early skip; an apply
		// re-checks it under the merge lock right before the carry
		// (removeDuplicate), where no merge can change the kept row first.
		keepID := libraryCopies[keepIdx].ID
		for _, dup := range stateful {
			listed, kerr := keepListed(store, groupID, keepID, rootDir, dryRun, removed)
			if kerr != nil || !listed {
				pkgLog.Warn("version-group cleanup keeping duplicate %s of group %s: a user has listening state on it and kept copy %s is not a book ABS lists (read error: %v)",
					logger.SanitizeLogValue(dup.ID), logger.SanitizeLogValue(groupID), logger.SanitizeLogValue(keepID), kerr)
				result.SkippedKeepNotListed++
				continue
			}
			if dryRun {
				result.StateCarried++
				result.DuplicatesRemoved++
				continue
			}
			if removeDuplicate(store, um, keepID, dup, audioOf[dup.ID], groupID, rootDir, result) {
				result.StateCarried++
			}
		}
	}

	return result, nil
}

// keepListed reports whether keepID is a book ABS lists
// (database.ABSLibraryFilter) after the group's primary hand-off. On an
// apply the hand-off has run, so it reads the row. A dry run made no
// hand-off: it projects one (versionprimary.ChooseSinglePrimary over the
// group without the duplicates it counted as removed) and tests the kept
// row with the primary flag that hand-off would leave it.
func keepListed(store VersionGroupStore, groupID, keepID, rootDir string, dryRun bool, removed map[string]bool) (bool, error) {
	keep, err := store.GetBookByID(keepID)
	if err != nil || keep == nil {
		return false, err
	}
	if !dryRun {
		return database.ABSLibraryFilter().Matches(keep), nil
	}
	members, err := store.GetBooksByVersionGroup(groupID)
	if err != nil {
		return false, err
	}
	members = slices.DeleteFunc(members, func(b database.Book) bool { return removed[b.ID] })
	primary, err := versionprimary.ChooseSinglePrimary(context.Background(), store, members, versionprimary.Env{RootDir: rootDir})
	if err != nil {
		return false, err
	}
	row := *keep
	if primary != "" {
		isPrimary := primary == keepID
		row.IsPrimaryVersion = &isPrimary
	}
	return database.ABSLibraryFilter().Matches(&row), nil
}

// errPathUnverifiable: whether a book_file row names a duplicate's path could
// not be answered, so its file is not removed and the duplicate is kept.
var errPathUnverifiable = errors.New("cannot verify no book_file row names the duplicate's path")

// bookFileNamingPath answers whether a book_file row of ANY book names path,
// retired rows included (BookFilesAtPath keeps them: a retired row still owns
// the path its shell had). It returns a description of the first such row, or
// "" when none does. Strict: a lookup that is not complete (memdb not serving)
// or a store that has none is an error wrapping errPathUnverifiable, never "no
// row", the same fail-closed reading as the purge's path check.
func bookFileNamingPath(store any, path string) (string, error) {
	lk, ok := database.AsCapability[database.BookFilePathLookup](store)
	if !ok {
		return "", fmt.Errorf("%w: the store has no book_file path lookup", errPathUnverifiable)
	}
	rows, err := database.BookFileRowsAtPathStrict(lk, path)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errPathUnverifiable, err)
	}
	if len(rows) == 0 {
		return "", nil
	}
	return fmt.Sprintf("%s is still book_file %s of book %s (%d row(s) at this path)", path, rows[0].ID, rows[0].BookID, len(rows)), nil
}

// errKeepNotListed: the kept copy is not a book ABS lists (keepListed), so a
// duplicate's users' state is not carried onto it.
var errKeepNotListed = errors.New("kept copy is not a book ABS lists")

// removeDuplicate removes one duplicate -- its book row, then its file in the
// library -- under the merge lock, right after a last check made under that
// same lock: with keepID non-empty, keepID must still be a book ABS lists
// (keepListed, re-read under the lock: a merge between the caller's check
// and the carry could have changed it) and its users' state is carried there
// first (merge.CarryStateThenHardDelete); without, it must still hold no
// state (merge.HardDeleteWithoutUserState). The duplicate must also still own
// no book_file rows, retired ones included (ownsNoRows). Any refusal keeps the
// duplicate and its file; a refusal of the book row after the carry (the store
// is the last word) keeps both and is reported as such
// (StateCarriedBookKept). The file is removed only after the row is gone. It
// reports whether the duplicate was removed.
//
// A primary hand-off that does not take the merge lock can still change the
// kept row after this re-check; the window is the carry itself.
func removeDuplicate(store VersionGroupStore, um merge.UserProgressMerger, keepID string, dup database.BookCore, audio keptAudio, groupID, rootDir string, result *VersionGroupCleanupResult) bool {
	if um == nil {
		pkgLog.Warn("version-group cleanup keeping duplicate %s of group %s: store cannot re-check or move users' listening state",
			logger.SanitizeLogValue(dup.ID), logger.SanitizeLogValue(groupID))
		if keepID != "" {
			result.SkippedHasUserState++
		} else {
			result.StateCheckErrors++
		}
		return false
	}
	// The library file the duplicate would lose, and whether a book_file row
	// still names it. Answered once, under the merge lock (a retire holds that
	// lock, so a row cannot be keyed at this path between this lookup and the
	// remove). With keepID it runs in the precheck, before the users' state is
	// carried, so a lookup that cannot be answered refuses with nothing moved.
	var (
		pathChecked bool
		hasFile     bool
		namedBy     string
	)
	checkPath := func() error {
		if pathChecked {
			return nil
		}
		if rootDir == "" || !pathutil.IsWithin(dup.FilePath, rootDir) {
			pathChecked = true
			return nil
		}
		if _, statErr := os.Stat(dup.FilePath); statErr != nil {
			pathChecked = true
			return nil
		}
		why, err := bookFileNamingPath(store, dup.FilePath)
		if err != nil {
			return err
		}
		if why == "" {
			// Nothing else names this file, so it goes with the book: only if
			// it is still the file compared with the kept copy's.
			if err := audio.stillHeld(); err != nil {
				return err
			}
		}
		pathChecked, hasFile, namedBy = true, true, why
		return nil
	}
	// The duplicate's book_file rows are counted again here, under the merge
	// lock and before the file is touched (database.CheckBookOwnsNoFiles: the
	// question DeleteBook asks, retired rows included). The caller's count was
	// made without the lock; a retire (which takes it) can key a row under the
	// duplicate after that, and os.Remove then deletes audio a retired version
	// of another book still names before DeleteBook refuses the book.
	ownsNoRows := func() error {
		return database.CheckBookOwnsNoFiles(store, dup.ID, "version-group cleanup of duplicate")
	}
	// Logged only past the guards, so the log never says a duplicate is
	// being removed when it is about to be kept.
	del := func() error {
		if err := ownsNoRows(); err != nil {
			return err
		}
		if err := checkPath(); err != nil {
			return err
		}
		slog.Info("version-group cleanup removing duplicate from group", "dupID", dup.ID, "dupPath", dup.FilePath, "groupID", groupID)
		// The book row goes FIRST and the file only after it: DeleteBook can
		// still refuse (a book_file row from a writer that does not take the
		// merge lock, landing after the count above), and the old order, file
		// first, then deleted the audio of a book that stayed. The other way
		// round the worst case is a file left on disk with no book, which a scan
		// finds again.
		if err := store.DeleteBook(dup.ID); err != nil {
			return err
		}
		switch {
		case hasFile && namedBy != "":
			// A retired row keeps the path of a shell it was retired out of; a
			// live row of another book can name it too. Either way the audio
			// belongs to that row: the duplicate's book row goes, the file stays
			// (the same outcome as a purge of a trashed book).
			pkgLog.Warn("version-group cleanup keeping the file of removed duplicate %s of group %s: %s",
				logger.SanitizeLogValue(dup.ID), logger.SanitizeLogValue(groupID), namedBy)
			result.FilesKeptReferenced++
		case hasFile:
			if err := os.Remove(dup.FilePath); err != nil {
				slog.Warn("failed to delete duplicate file", "dup", dup.FilePath, "err", err)
				result.FileDeleteErrors++
			} else {
				result.FilesDeleted++
			}
		}
		return nil
	}
	var err error
	if keepID != "" {
		precheck := func() error {
			// First: a duplicate that gained rows is refused before its users'
			// state is carried anywhere, not after.
			if err := ownsNoRows(); err != nil {
				return err
			}
			listed, kerr := keepListed(store, groupID, keepID, rootDir, false, nil)
			if kerr != nil {
				return fmt.Errorf("%w (read error: %w)", errKeepNotListed, kerr)
			}
			if !listed {
				return errKeepNotListed
			}
			return checkPath()
		}
		err = merge.CarryStateThenHardDelete(um, keepID, dup.ID, precheck, del)
	} else {
		err = merge.HardDeleteWithoutUserState(um, dup.ID, del)
	}
	switch {
	case err == nil:
		result.DuplicatesRemoved++
		return true
	case errors.Is(err, database.ErrBookOwnsFiles) && keepID != "" && !errors.Is(err, merge.ErrCarryPrecheckRefused):
		// The precheck passed and the state was carried to keepID; only then
		// did DeleteBook refuse, for rows that landed from a writer that does
		// not take the merge lock. The duplicate and its file stay, the state
		// is on the kept copy.
		pkgLog.Warn("version-group cleanup kept duplicate %s of group %s and its file AFTER carrying its users' listening state to %s: the store then refused the delete because it gained book_file rows: %v",
			logger.SanitizeLogValue(dup.ID), logger.SanitizeLogValue(groupID), logger.SanitizeLogValue(keepID), err)
		result.StateCarriedBookKept++
		result.WriteErrors++
	case errors.Is(err, database.ErrBookOwnsFiles):
		// Rows landed since the caller's count (see ownsNoRows), and the
		// refusal came before anything moved: nothing was carried and the file
		// was not touched.
		pkgLog.Warn("version-group cleanup keeping duplicate %s of group %s and its file: it gained book_file rows since the check: %v",
			logger.SanitizeLogValue(dup.ID), logger.SanitizeLogValue(groupID), err)
		result.SkippedOwnsFiles++
		if errors.Is(err, database.ErrBookHoldsRetiredVersions) {
			result.SkippedHoldsRetired++
		}
	case errors.Is(err, errAudioNotInKept):
		pkgLog.Warn("version-group cleanup keeping duplicate %s of group %s and its file: %v",
			logger.SanitizeLogValue(dup.ID), logger.SanitizeLogValue(groupID), err)
		result.SkippedAudioNotInKept++
	case errors.Is(err, errPathUnverifiable):
		pkgLog.Warn("version-group cleanup keeping duplicate %s of group %s and its file: %v",
			logger.SanitizeLogValue(dup.ID), logger.SanitizeLogValue(groupID), err)
		result.PathCheckErrors++
	case errors.Is(err, errKeepNotListed):
		pkgLog.Warn("version-group cleanup keeping duplicate %s of group %s: a user has listening state on it and kept copy %s is not a book ABS lists (re-checked under the merge lock): %v",
			logger.SanitizeLogValue(dup.ID), logger.SanitizeLogValue(groupID), logger.SanitizeLogValue(keepID), err)
		result.SkippedKeepNotListed++
	case errors.Is(err, merge.ErrStateCarryIncomplete):
		pkgLog.Warn("version-group cleanup keeping duplicate %s of group %s: its users' listening state could not be carried to %s: %v",
			logger.SanitizeLogValue(dup.ID), logger.SanitizeLogValue(groupID), logger.SanitizeLogValue(keepID), err)
		result.SkippedHasUserState++
	case errors.Is(err, merge.ErrUserStateCheckFailed):
		pkgLog.Warn("version-group cleanup keeping duplicate %s of group %s: could not re-check its users' listening state right before the delete: %v",
			logger.SanitizeLogValue(dup.ID), logger.SanitizeLogValue(groupID), err)
		result.StateCheckErrors++
	case errors.Is(err, merge.ErrUserStateOnDoomedBook):
		pkgLog.Warn("version-group cleanup keeping duplicate %s of group %s: listening state found on it right before the delete: %v",
			logger.SanitizeLogValue(dup.ID), logger.SanitizeLogValue(groupID), err)
		result.StateReappeared++
	default:
		slog.Warn("failed to delete duplicate book record", "dup", dup.ID, "err", err)
		result.WriteErrors++
	}
	return false
}

// handOffPrimary runs versionprimary.EnsureSinglePrimary on group gid after
// a pass here retired or re-flagged one of its members, so the group ends
// with one live eligible primary, or is held (nothing written) for
// version-group-primary-repair. A failure is logged; the caller decides
// whether to count it. An empty gid is a no-op.
func handOffPrimary(store VersionGroupStore, gid, rootDir string) (versionprimary.HandoffResult, error) {
	res, err := versionprimary.EnsureSinglePrimary(context.Background(), store, gid, versionprimary.Env{RootDir: rootDir})
	if err != nil {
		pkgLog.Warn("version group %s: primary hand-off failed: %v", logger.SanitizeLogValue(gid), err)
	}
	return res, err
}

// handOffRetired hands on the primary of a just-retired book's group, if it
// has one. written is the row as the retiring write left it.
func handOffRetired(store VersionGroupStore, written *database.Book, rootDir string) {
	if written == nil || written.VersionGroupID == nil || *written.VersionGroupID == "" {
		return
	}
	_, _ = handOffPrimary(store, *written.VersionGroupID, rootDir)
}

// FindBrokenSegmentBooks finds books whose segment files don't exist on disk
// and optionally marks the ones with no audio left as needs_review and for
// deletion. A book with any audio left (a file record on disk, or audio in its
// folder no record names) is reported and kept (KeptWithAudio).
func FindBrokenSegmentBooks(store VersionGroupStore, dryRun bool) (*BrokenSegmentResult, error) {
	allBooks, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to get books: %w", err)
	}

	result := &BrokenSegmentResult{}
	now := time.Now()
	needsReview := "needs_review"

	// Each book does a directory stat + GetBookFiles + a per-segment stat storm +
	// (non-dry-run) a ModifyBook write — a whole-library-scale I/O-bound loop and
	// a CLAUDE.md concurrency-mandate hotspot. Shard the OUTER loop across a bounded
	// worker pool. Correctness under concurrency:
	//   - Work partitions by book index, so each book (and its DB row) is touched
	//     by exactly one worker; the per-book ModifyBook writes are to disjoint keys
	//     and never race (they also only flip LibraryState/MarkedForDeletion, not
	//     any secondary-indexed field, so no cross-book index contention).
	//   - Per-book output lands in its own index slot (entries[i]); result.Details
	//     is folded in book order afterwards, so it is identical to the former
	//     sequential append order.
	//   - Counters are atomic and assigned once at the end.
	// Snapshot the root once: the workers below read it, and must not read
	// the global config after a test (or a settings write) replaces it.
	rootDir := libroot.Dir()
	entries := make([]*BrokenSegmentEntry, len(allBooks))
	var booksChecked, brokenBooks, markedForReview, keptWithAudio int64
	var g errgroup.Group
	g.SetLimit(cpuPoolLimit())
	for i := range allBooks {
		book := allBooks[i]
		// Only check directory-based books in import paths (not in library)
		if rootDir != "" && pathutil.IsWithin(book.FilePath, rootDir) {
			continue
		}
		g.Go(func() error {
			info, serr := os.Stat(book.FilePath)
			if serr != nil || !info.IsDir() {
				return nil
			}

			files, segErr := store.GetBookFiles(book.ID)
			if segErr != nil || len(files) == 0 {
				return nil
			}

			atomic.AddInt64(&booksChecked, 1)
			var missingPaths []string
			activeCount := 0
			for _, f := range files {
				if f.Missing || f.FilePath == "" {
					continue
				}
				activeCount++
				if _, ferr := os.Stat(f.FilePath); os.IsNotExist(ferr) {
					missingPaths = append(missingPaths, f.FilePath)
				}
			}

			if len(missingPaths) == 0 {
				return nil
			}

			entries[i] = &BrokenSegmentEntry{
				BookID:          book.ID,
				Title:           book.Title,
				FilePath:        book.FilePath,
				TotalSegments:   activeCount,
				MissingSegments: len(missingPaths),
				MissingPaths:    missingPaths,
			}
			atomic.AddInt64(&brokenBooks, 1)

			if why := audioLeft(store, &book, files); why != "" {
				entries[i].KeptReason = why
				atomic.AddInt64(&keptWithAudio, 1)
				return nil
			}
			if !dryRun {
				// ModifyBook re-reads the full row (book is a Core projection
				// here) under the book's write lock and sets only the three
				// review columns, so a column another writer commits meanwhile
				// is not reverted (audit A1#15). The segment stats above stay
				// outside the lock. A row already marked is left alone but
				// still counted: it is in the state the counter reports.
				written, uerr := store.ModifyBook(book.ID, func(b *database.Book) error {
					if b.LibraryState != nil && *b.LibraryState == needsReview &&
						b.MarkedForDeletion != nil && *b.MarkedForDeletion {
						return database.ErrSkipBookWrite
					}
					b.LibraryState = &needsReview
					b.MarkedForDeletion = new(true)
					b.MarkedForDeletionAt = &now
					return nil
				})
				switch {
				case uerr != nil:
					pkgLog.Warn("failed to mark broken book %s: %v", book.ID, uerr)
				case written == nil:
					pkgLog.Warn("broken book %s vanished before it could be marked for review", book.ID)
				default:
					atomic.AddInt64(&markedForReview, 1)
					// The mark soft-deletes the book, so a group it was
					// primary of hands the flag on. Workers marking two
					// members of one group are serialised by the hand-off's
					// per-group lock.
					handOffRetired(store, written, rootDir)
				}
			}
			return nil
		})
	}
	_ = g.Wait() // per-book errors are logged and skipped, never fatal

	for _, e := range entries {
		if e != nil {
			result.Details = append(result.Details, *e)
		}
	}
	result.BooksChecked = int(booksChecked)
	result.BrokenBooks = int(brokenBooks)
	result.MarkedForReview = int(markedForReview)
	result.KeptWithAudio = int(keptWithAudio)

	return result, nil
}

// audioLeft says what audio a book with missing files still has, or "" when none
// is left. A file whose state cannot be read counts as audio.
func audioLeft(store VersionGroupStore, b *database.BookCore, files []database.BookFile) string {
	for i := range files {
		if files[i].FilePath == "" {
			continue
		}
		if _, err := os.Stat(files[i].FilePath); !os.IsNotExist(err) {
			return "still has " + files[i].FilePath
		}
	}
	if err := audioguard.CheckRecorded(store, &database.Book{ID: b.ID, FilePath: b.FilePath}, files); err != nil {
		return err.Error()
	}
	return ""
}

// novgKey groups books MergeNoVGDuplicates may treat as one: the same title by
// the same author (0 for none).
type novgKey struct {
	title    string
	authorID int
}

func novgKeyOf(b *database.BookCore) novgKey {
	k := novgKey{title: strings.TrimSpace(strings.ToLower(b.Title))}
	if b.AuthorID != nil {
		k.authorID = *b.AuthorID
	}
	return k
}

// novgNotACopy says why dup must not be trashed as a copy of keep, or "" when it
// may be: keep holds every file of dup (audioguard.NotHeldBy), and no audio of
// dup's is off the record. Title and author name a work, not a recording.
func novgNotACopy(store VersionGroupStore, dup, keep *database.BookCore) string {
	dupFiles, err := store.GetBookFiles(dup.ID)
	if err != nil {
		return "its files could not be read: " + err.Error()
	}
	keepFiles, err := store.GetBookFiles(keep.ID)
	if err != nil {
		return "the files of " + keep.ID + " could not be read: " + err.Error()
	}
	d := &database.Book{ID: dup.ID, FilePath: dup.FilePath}
	if lost := audioguard.NotHeldBy(d, dupFiles, &database.Book{ID: keep.ID, FilePath: keep.FilePath}, keepFiles); lost != "" {
		return keep.ID + " does not hold its file " + lost
	}
	if dup.FilePath != keep.FilePath {
		if err := audioguard.CheckRecorded(store, d, dupFiles); err != nil {
			return err.Error()
		}
	}
	return ""
}

// MergeNoVGDuplicates finds no-VG books that match VG books by title and author, merges metadata, and soft-deletes.
// It also deduplicates among the remaining no-VG orphans (keeping one per title and author, soft-deleting extras).
// A match whose audio the kept book does not hold is left alone (HeldDifferentAudio).
func MergeNoVGDuplicates(store VersionGroupStore, rootDir string, dryRun bool) (*MergeDuplicatesResult, error) {
	result := &MergeDuplicatesResult{}

	// Load all books in pages. Core-typed: grouping/keeper-selection only needs
	// ID/Title/FilePath/VersionGroupID/IsPrimaryVersion, all Core-safe fields.
	allBooks, err := loadAllBooksCore(store)
	if err != nil {
		return nil, fmt.Errorf("failed to get books: %w", err)
	}

	// Index VG primary books by normalized title
	vgPrimaryByTitle := make(map[novgKey]*database.BookCore)
	var noVGBooks []database.BookCore

	for i := range allBooks {
		b := &allBooks[i]
		if b.VersionGroupID != nil && *b.VersionGroupID != "" {
			if b.IsPrimaryVersion != nil && *b.IsPrimaryVersion {
				vgPrimaryByTitle[novgKeyOf(b)] = b
			}
		} else {
			if rootDir != "" && pathutil.IsWithin(b.FilePath, rootDir) {
				noVGBooks = append(noVGBooks, *b)
			}
		}
	}

	result.TotalNoVG = len(noVGBooks)
	now := time.Now()
	deletedState := "deleted"

	// softDelete marks one book deleted through ModifyBook: the three columns
	// are set on the row as it is under the book's write lock, so a column
	// another writer committed since the hydrate is not reverted (audit
	// A1#15). A row already soft-deleted is left alone; a row that vanished is
	// an error, as the old whole-row write of a missing row was.
	softDelete := func(id string) error {
		written, err := store.ModifyBook(id, func(b *database.Book) error {
			if b.MarkedForDeletion != nil && *b.MarkedForDeletion &&
				b.LibraryState != nil && *b.LibraryState == deletedState {
				return database.ErrSkipBookWrite
			}
			b.MarkedForDeletion = new(true)
			b.MarkedForDeletionAt = &now
			// The label overwrites the state; remember it for a restore.
			database.RememberLibraryStateBeforeTrash(b)
			b.LibraryState = &deletedState
			return nil
		})
		if err != nil {
			return err
		}
		if written == nil {
			return fmt.Errorf("book %s vanished before it could be soft-deleted", id)
		}
		// The candidates are chosen with no version group, so this is
		// normally a no-op; a book grouped since the load hands its
		// group's primary on.
		handOffRetired(store, written, rootDir)
		return nil
	}

	// hydrated caches full (heavy-field) Book rows fetched via GetBookByID, keyed
	// by ID. MergeBookMetadata reads/writes heavy fields (e.g. Description) that
	// BookCore does not carry, and every writeback below MUST target a hydrated
	// full row, never a Core value, or Author/Series would be wiped on Pebble.
	// The shared cache also preserves the original in-memory-accumulation
	// semantics: when several dupes merge into the same primary/keeper, later
	// merges see the earlier ones' effects (matches pre-refactor pointer reuse).
	hydrated := make(map[string]*database.Book)
	hydrate := func(id string) (*database.Book, error) {
		if b, ok := hydrated[id]; ok {
			return b, nil
		}
		full, err := store.GetBookByID(id)
		if err != nil || full == nil {
			return nil, err
		}
		hydrated[id] = full
		return full, nil
	}

	hold := func(dup *database.BookCore, keepID, why string) {
		result.HeldDifferentAudio++
		result.Details = append(result.Details, MergeDuplicateEntry{
			DuplicateID: dup.ID, PrimaryID: keepID, Title: dup.Title, Action: "held_different_audio", Reason: why})
	}

	// Phase 1: Match no-VG books against existing VG primaries
	handled := make(map[string]bool)

	for i := range noVGBooks {
		dupeCore := &noVGBooks[i]
		primaryCore, found := vgPrimaryByTitle[novgKeyOf(dupeCore)]
		if !found {
			continue
		}
		if why := novgNotACopy(store, dupeCore, primaryCore); why != "" {
			hold(dupeCore, primaryCore.ID, why)
			continue
		}

		handled[dupeCore.ID] = true
		result.MatchedToVG++
		entry := MergeDuplicateEntry{
			DuplicateID: dupeCore.ID,
			PrimaryID:   primaryCore.ID,
			Title:       dupeCore.Title,
		}

		primary, perr := hydrate(primaryCore.ID)
		if perr != nil || primary == nil {
			slog.Warn("merge-dupes failed to hydrate primary", "primary", primaryCore.ID, "err", perr)
			entry.Action = "error"
			result.Errors++
			result.Details = append(result.Details, entry)
			continue
		}
		dupe, derr := hydrate(dupeCore.ID)
		if derr != nil || dupe == nil {
			slog.Warn("merge-dupes failed to hydrate dupe", "dupe", dupeCore.ID, "err", derr)
			entry.Action = "error"
			result.Errors++
			result.Details = append(result.Details, entry)
			continue
		}

		// Dry run merges into the hydrated copy (nothing is written). A real
		// run merges into the STORED row under its lock, so "fill where empty"
		// is decided on the fresh row and a column a concurrent writer filled
		// since the hydrate is kept, not overwritten with the dupe's value.
		var merged []string
		var written *database.Book
		var merr error
		if dryRun {
			merged, merr = mergeBookMetadataRespectingLocks(store, primary, dupe)
			database.DropDanglingSeriesRef(store, primary, "reconcile.merge-primary")
		} else {
			written, merged, merr = mergeDupeIntoStoredRow(store, primary, dupe, "reconcile.merge-primary")
		}
		if merr != nil {
			pkgLog.Warn("merge-dupes failed to merge into primary %s: %v", primary.ID, merr)
			entry.Action = "error"
			result.Errors++
			result.Details = append(result.Details, entry)
			continue
		}
		entry.FieldsMerged = merged

		if !dryRun {
			// Later dupes merging into this primary work from the row as
			// written, so they see this merge and any concurrent columns.
			hydrated[primary.ID] = written
			if len(merged) > 0 {
				result.MetadataMerged++
			}
			if err := softDelete(dupe.ID); err != nil {
				slog.Warn("merge-dupes failed to soft-delete", "dupe", dupe.ID, "err", err)
				entry.Action = "error"
				result.Errors++
			} else {
				result.SoftDeleted++
				if len(merged) > 0 {
					entry.Action = "merged_and_deleted"
				} else {
					entry.Action = "deleted_no_merge_needed"
				}
			}
		} else {
			result.SoftDeleted++
			if len(merged) > 0 {
				entry.Action = "would_merge_and_delete"
				result.MetadataMerged++
			} else {
				entry.Action = "would_delete_no_merge_needed"
			}
		}
		result.Details = append(result.Details, entry)
	}

	// Phase 2: Deduplicate among remaining no-VG orphans (same title → keep one, delete rest)
	orphansByTitle := make(map[novgKey][]*database.BookCore)
	for i := range noVGBooks {
		b := &noVGBooks[i]
		if handled[b.ID] {
			continue
		}
		k := novgKeyOf(b)
		orphansByTitle[k] = append(orphansByTitle[k], b)
	}

	for _, group := range orphansByTitle {
		if len(group) <= 1 {
			continue
		}

		// Pick the best keeper: prefer directory-based (multi-file) paths, then longest path
		bestIdx := 0
		for i := 1; i < len(group); i++ {
			bestIsDir := !strings.Contains(filepath.Base(group[bestIdx].FilePath), ".")
			currIsDir := !strings.Contains(filepath.Base(group[i].FilePath), ".")
			if currIsDir && !bestIsDir {
				bestIdx = i
			} else if currIsDir == bestIsDir {
				if len(group[i].FilePath) < len(group[bestIdx].FilePath) {
					bestIdx = i
				}
			}
		}

		keeperCore := group[bestIdx]
		keeper, kerr := hydrate(keeperCore.ID)
		if kerr != nil || keeper == nil {
			slog.Warn("merge-self-dupes failed to hydrate keeper", "keeper", keeperCore.ID, "err", kerr)
			continue
		}
		for i, dupeCore := range group {
			if i == bestIdx {
				continue
			}
			if why := novgNotACopy(store, dupeCore, keeperCore); why != "" {
				hold(dupeCore, keeperCore.ID, why)
				continue
			}

			result.SelfDuplicates++
			entry := MergeDuplicateEntry{
				DuplicateID: dupeCore.ID,
				PrimaryID:   keeper.ID,
				Title:       dupeCore.Title,
			}

			dupe, derr := hydrate(dupeCore.ID)
			if derr != nil || dupe == nil {
				slog.Warn("merge-self-dupes failed to hydrate dupe", "dupe", dupeCore.ID, "err", derr)
				entry.Action = "error"
				result.Errors++
				result.Details = append(result.Details, entry)
				continue
			}

			// See the primary merge above: dry run merges into the hydrated
			// copy, a real run merges into the stored row under its lock.
			var merged []string
			var written *database.Book
			var merr error
			if dryRun {
				merged, merr = mergeBookMetadataRespectingLocks(store, keeper, dupe)
				database.DropDanglingSeriesRef(store, keeper, "reconcile.merge-keeper")
			} else {
				written, merged, merr = mergeDupeIntoStoredRow(store, keeper, dupe, "reconcile.merge-keeper")
			}
			if merr != nil {
				pkgLog.Warn("merge-self-dupes failed to merge into keeper %s: %v", keeper.ID, merr)
				entry.Action = "error"
				result.Errors++
				result.Details = append(result.Details, entry)
				continue
			}
			entry.FieldsMerged = merged

			if !dryRun {
				// Later dupes merge into the row as written.
				keeper = written
				hydrated[keeper.ID] = written
				if len(merged) > 0 {
					result.MetadataMerged++
				}
				if err := softDelete(dupe.ID); err != nil {
					slog.Warn("merge-self-dupes failed to soft-delete", "dupe", dupe.ID, "err", err)
					entry.Action = "error"
					result.Errors++
				} else {
					result.SoftDeleted++
					entry.Action = "self_dupe_deleted"
				}
			} else {
				result.SoftDeleted++
				entry.Action = "would_delete_self_dupe"
				if len(merged) > 0 {
					result.MetadataMerged++
				}
			}
			result.Details = append(result.Details, entry)
		}
	}

	// Count remaining orphans (unique no-VG books with no match)
	remaining := 0
	for _, group := range orphansByTitle {
		if len(group) >= 1 {
			remaining++
		}
	}
	result.RemainingOrphans = remaining

	return result, nil
}

// mergeDupeStore is what mergeDupeIntoStoredRow needs: the locked write and
// the field-lock read (DropDanglingSeriesRef takes any store).
type mergeDupeStore interface {
	bookWriter
	fieldLockReader
}

// mergeDupeIntoStoredRow merges src's metadata into the STORED row for cached
// (the hydrated copy of the winner) under that row's write lock. "Fill where
// empty" is decided on the fresh row, so a column a concurrent writer filled
// between the hydrate and this write is kept rather than overwritten with the
// dupe's value (audit A1#15; the earlier snapshot-and-diff write decided it on
// the stale copy). The field locks and the dangling-series check are read
// OUTSIDE the lock; inside it only pure struct work runs. A dangling series
// ref found on cached is cleared on the stored row when it still points at
// that series. Returns the row as written (the unchanged row when nothing
// merged) and the merged field names, locked fields excluded. A row that
// vanished is an error, as the old whole-row UpdateBook of a missing row was.
func mergeDupeIntoStoredRow(store mergeDupeStore, cached, src *database.Book, caller string) (*database.Book, []string, error) {
	locks, err := database.LoadFieldLocks(store, cached.ID)
	if err != nil {
		return nil, nil, err
	}
	var danglingSID *int
	if cached.SeriesID != nil {
		sid := *cached.SeriesID
		if database.DropDanglingSeriesRef(store, cached, caller) {
			danglingSID = &sid
		}
	}
	var merged []string
	var restored []string
	written, err := store.ModifyBook(cached.ID, func(b *database.Book) error {
		// The caller trashes src next. Into a winner that was itself trashed or
		// merged away since the listing, that would leave neither copy.
		if b.IsRetired() {
			return fmt.Errorf("book %s was put away (trashed or merged) since it was listed; nothing was merged into it", cached.ID)
		}
		merged, restored = nil, nil
		changed := false
		if danglingSID != nil && b.SeriesID != nil && *b.SeriesID == *danglingSID {
			b.SeriesID = nil
			changed = true
		}
		var all []string
		restored = locks.Apply(b, func(b *database.Book) {
			all = MergeBookMetadata(b, src)
			// The fill can lay the dupe's series on the winner, and the dupe can
			// name one that was deleted; a book write refuses that, which would
			// fail the whole merge. Dropped here, inside the lock guard, so a
			// locked series_id is still restored. A dropped fill is not "merged";
			// a dropped link the row already had is a change of its own.
			if database.DropDanglingSeriesRef(store, b, caller) {
				filled := false
				all = slices.DeleteFunc(all, func(n string) bool {
					if n == "series_id" {
						filled = true
						return true
					}
					return false
				})
				if !filled {
					changed = true
				}
			}
		})
		for _, name := range all {
			if !slices.Contains(restored, name) {
				merged = append(merged, name)
			}
		}
		if len(merged) > 0 {
			changed = true
		}
		if !changed {
			return database.ErrSkipBookWrite
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if written == nil {
		return nil, nil, fmt.Errorf("book %s vanished before the merged metadata could be written", cached.ID)
	}
	if len(restored) > 0 {
		pkgLog.Info("merge left the winner's user-locked fields alone book=%s locked=%v", cached.ID, restored)
	}
	return written, merged, nil
}

// mergeBookMetadataRespectingLocks is MergeBookMetadata behind the user's
// field locks on dst (the winner). "Fill where empty" is exactly the write a
// locked BLANK exists to forbid: the user cleared the field and locked it, and
// the loser's stale value must not resurrect it. Lock reads fail closed -- an
// error means nothing was merged and dst is untouched. The returned list is
// what actually changed, with the restored (locked) fields removed.
func mergeBookMetadataRespectingLocks(store fieldLockReader, dst, src *database.Book) ([]string, error) {
	locks, err := database.LoadFieldLocks(store, dst.ID)
	if err != nil {
		return nil, err
	}
	var merged []string
	restored := locks.Apply(dst, func(b *database.Book) { merged = MergeBookMetadata(b, src) })
	if len(restored) == 0 {
		return merged, nil
	}
	kept := make([]string, 0, len(merged))
	for _, name := range merged {
		if !slices.Contains(restored, name) {
			kept = append(kept, name)
		}
	}
	slog.Info("merge left the winner's user-locked fields alone", "book", dst.ID, "locked", restored)
	return kept, nil
}

// MergeBookMetadata copies non-empty metadata fields from src to dst where dst field is empty.
// Returns list of field names that were merged. The names it reports for the
// user-lockable columns are the database.FieldKey* vocabulary, so a caller can
// subtract database.FieldLocks.Apply's restored list from it -- use
// mergeBookMetadataRespectingLocks for that, never this directly on a store row.
func MergeBookMetadata(dst, src *database.Book) []string {
	var merged []string

	if dst.Narrator == nil && src.Narrator != nil {
		dst.Narrator = src.Narrator
		merged = append(merged, "narrator")
	}
	if dst.NarratorsJSON == nil && src.NarratorsJSON != nil {
		dst.NarratorsJSON = src.NarratorsJSON
		merged = append(merged, "narrators_json")
	}
	if dst.Description == nil && src.Description != nil {
		dst.Description = src.Description
		merged = append(merged, "description")
	}
	if dst.Language == nil && src.Language != nil {
		dst.Language = src.Language
		merged = append(merged, "language")
	}
	if dst.Publisher == nil && src.Publisher != nil {
		dst.Publisher = src.Publisher
		merged = append(merged, "publisher")
	}
	if dst.PrintYear == nil && src.PrintYear != nil {
		dst.PrintYear = src.PrintYear
		merged = append(merged, "print_year")
	}
	if dst.AudiobookReleaseYear == nil && src.AudiobookReleaseYear != nil {
		dst.AudiobookReleaseYear = src.AudiobookReleaseYear
		merged = append(merged, "audiobook_release_year")
	}
	if dst.ISBN10 == nil && src.ISBN10 != nil {
		dst.ISBN10 = src.ISBN10
		merged = append(merged, "isbn10")
	}
	if dst.ISBN13 == nil && src.ISBN13 != nil {
		dst.ISBN13 = src.ISBN13
		merged = append(merged, "isbn13")
	}
	if dst.ASIN == nil && src.ASIN != nil {
		dst.ASIN = src.ASIN
		merged = append(merged, "asin")
	}
	if dst.OpenLibraryID == nil && src.OpenLibraryID != nil {
		dst.OpenLibraryID = src.OpenLibraryID
		merged = append(merged, "open_library_id")
	}
	if dst.HardcoverID == nil && src.HardcoverID != nil {
		dst.HardcoverID = src.HardcoverID
		merged = append(merged, "hardcover_id")
	}
	if dst.GoogleBooksID == nil && src.GoogleBooksID != nil {
		dst.GoogleBooksID = src.GoogleBooksID
		merged = append(merged, "google_books_id")
	}
	if dst.Edition == nil && src.Edition != nil {
		dst.Edition = src.Edition
		merged = append(merged, "edition")
	}
	if dst.CoverURL == nil && src.CoverURL != nil {
		dst.CoverURL = src.CoverURL
		merged = append(merged, "cover_url")
	}
	if dst.Duration == nil && src.Duration != nil {
		dst.Duration = src.Duration
		merged = append(merged, "duration")
	}
	if dst.Bitrate == nil && src.Bitrate != nil {
		dst.Bitrate = src.Bitrate
		merged = append(merged, "bitrate")
	}
	if dst.Codec == nil && src.Codec != nil {
		dst.Codec = src.Codec
		merged = append(merged, "codec")
	}
	if dst.SampleRate == nil && src.SampleRate != nil {
		dst.SampleRate = src.SampleRate
		merged = append(merged, "sample_rate")
	}
	if dst.Channels == nil && src.Channels != nil {
		dst.Channels = src.Channels
		merged = append(merged, "channels")
	}
	if dst.FileHash == nil && src.FileHash != nil {
		dst.FileHash = src.FileHash
		merged = append(merged, "file_hash")
	}
	if dst.FileSize == nil && src.FileSize != nil {
		dst.FileSize = src.FileSize
		merged = append(merged, "file_size")
	}
	// iTunes fields
	if dst.ITunesPersistentID == nil && src.ITunesPersistentID != nil {
		dst.ITunesPersistentID = src.ITunesPersistentID
		merged = append(merged, "itunes_persistent_id")
	}
	if dst.ITunesPlayCount == nil && src.ITunesPlayCount != nil {
		dst.ITunesPlayCount = src.ITunesPlayCount
		merged = append(merged, "itunes_play_count")
	}
	if dst.ITunesRating == nil && src.ITunesRating != nil {
		dst.ITunesRating = src.ITunesRating
		merged = append(merged, "itunes_rating")
	}
	if dst.ITunesBookmark == nil && src.ITunesBookmark != nil {
		dst.ITunesBookmark = src.ITunesBookmark
		merged = append(merged, "itunes_bookmark")
	}
	// Author/Series: only merge if dst has none
	if dst.AuthorID == nil && src.AuthorID != nil {
		dst.AuthorID = src.AuthorID
		merged = append(merged, "author_id")
	}
	if dst.SeriesID == nil && src.SeriesID != nil {
		dst.SeriesID = src.SeriesID
		merged = append(merged, "series_id")
	}
	if dst.SeriesSequence == nil && src.SeriesSequence != nil {
		dst.SeriesSequence = src.SeriesSequence
		merged = append(merged, "series_sequence")
	}

	return merged
}

// loadAllBooksCore enumerates the whole library in ONE store call (limit 0 =
// unbounded on both store paths) instead of offset pages. Offset paging reads
// each page from whichever memdb SNAPSHOT is current, and the reconciler swaps
// snapshots asynchronously — a swap between page N and N+1 shifts every
// position, silently skipping or repeating rows. Observed in CI (run
// 30702594886): AssignOrphanVGs enumerated 39 of 40 books and reported
// success, total_checked=39, no error, no signal. One call reads one
// consistent snapshot; there is no cross-page window at all.
func loadAllBooksCore(store Store) ([]database.BookCore, error) {
	return store.GetAllBooksCore(0, 0)
}

// AssignOrphanVGs finds books in the library directory that have no version group,
// creates a VG for each, and marks them as primary.
// AssignOrphanVGs assigns a fresh VersionGroupID to every library book that
// doesn't have one yet. The candidate scan is serial (cheap, no I/O beyond
// the initial paginated load), but the per-candidate work — a ModifyBook, a
// locked read plus a write-back — is two DB calls per book, which on
// a whole-library scale collection is a CLAUDE.md concurrency-mandate
// hotspot if left serial. It is parallelized across a bounded worker pool
// (runtime.NumCPU()) below, sharded over the candidates slice so each worker
// only ever touches its own disjoint book row — no two workers can race on
// the same book.
//
// Clobber guard: because the initial scan and the per-book hydrate/write are
// not atomic, another process (a sibling worker in this same pool, a
// concurrent regroup apply, or a merge) can assign a VersionGroupID to a book
// in between. ModifyBook re-reads the full record under the book's write
// lock; if VersionGroupID is non-empty there, the worker skips the write
// rather than clobbering the concurrent assignment.
func AssignOrphanVGs(store Store, rootDir string) (*AssignVGResult, error) {
	result := &AssignVGResult{}

	allBooks, err := loadAllBooksCore(store)
	if err != nil {
		return nil, fmt.Errorf("failed to get books: %w", err)
	}

	// Serial pre-filter: no I/O, just in-memory field checks.
	var candidates []database.BookCore
	for i := range allBooks {
		c := &allBooks[i]
		result.TotalChecked++

		// Skip books that already have a VG
		if c.VersionGroupID != nil && *c.VersionGroupID != "" {
			result.AlreadyHasVG++
			continue
		}

		// Only process books in the library directory
		if rootDir == "" || !pathutil.IsWithin(c.FilePath, rootDir) {
			result.NotInLibrary++
			continue
		}

		candidates = append(candidates, *c)
	}

	total := len(candidates)
	if total == 0 {
		return result, nil
	}

	var assigned, skippedConcurrent, skippedRetired, errCount, processed int64
	logProgress := func() {
		if n := atomic.AddInt64(&processed, 1); n%500 == 0 {
			slog.Info("assign-orphan-vgs progress", "processed", n, "total", total)
		}
	}

	var g errgroup.Group
	g.SetLimit(cpuPoolLimit())
	for i := range candidates {
		c := &candidates[i]
		g.Go(func() error {
			defer logProgress()

			// ModifyBook re-reads the full row (c is a Core projection) under
			// the book's write lock and sets only the three columns below, so a
			// column another writer commits meanwhile is not reverted (audit
			// A1#15). The clobber guard (doc comment above) runs on that locked
			// re-read, so a VersionGroupID that landed since the scan is seen
			// and left alone rather than overwritten.
			plannedVGID := fmt.Sprintf("vg-%s", ulid.Make().String())
			isPrimary := true
			organizedState := "organized"
			// The book joins a group from none: hold the no-group sentinel and
			// the new group across this one write (per book, not the loop), so
			// a reader relying on an ungrouped book staying ungrouped
			// (itunes.regroup's apply) sees it join only after it releases.
			unlockGroups := versionprimary.LockGroups("", plannedVGID)
			written, retired, err := database.ModifyLiveBook(store, c.ID, func(b *database.Book) error {
				if b.VersionGroupID != nil && *b.VersionGroupID != "" {
					return errVGAssignedConcurrently
				}
				b.VersionGroupID = &plannedVGID
				b.IsPrimaryVersion = &isPrimary
				b.LibraryState = &organizedState
				return nil
			})
			unlockGroups()
			switch {
			case errors.Is(err, errVGAssignedConcurrently):
				atomic.AddInt64(&skippedConcurrent, 1)
			case err != nil:
				pkgLog.Warn("assign-orphan-vgs failed to write book %s: %v", c.ID, err)
				atomic.AddInt64(&errCount, 1)
			case written == nil:
				pkgLog.Warn("assign-orphan-vgs: book %s vanished before its version group could be assigned", c.ID)
				atomic.AddInt64(&errCount, 1)
			case retired:
				// Merged away or trashed: "organized" and primary would
				// put it back beside its survivor.
				atomic.AddInt64(&skippedRetired, 1)
			default:
				atomic.AddInt64(&assigned, 1)
			}
			return nil
		})
	}
	_ = g.Wait() // per-book errors are counted, not fatal to the whole run

	result.Assigned = int(assigned)
	result.SkippedConcurrentAssignment = int(skippedConcurrent)
	result.SkippedRetired = int(skippedRetired)
	result.Errors += int(errCount)

	slog.Info("assign-orphan-vgs summary",
		"total_checked", result.TotalChecked,
		"assigned", result.Assigned,
		"skipped_already_grouped", result.AlreadyHasVG,
		"skipped_concurrent_assignment", result.SkippedConcurrentAssignment,
		"skipped_retired", result.SkippedRetired,
		"errors", result.Errors,
	)

	return result, nil
}
