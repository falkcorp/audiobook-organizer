// file: internal/externalids/backfill.go
// guid: b8c9d0e1-f2a3-b4c5-d6e7-f8a9b0c1d2e3

package externalids

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/walkresume"
)

// backfillYieldLog carries the pause notices the resumable passes emit.
var backfillYieldLog = logger.New("externalids.backfill")

// ExternalIDBackfillStore defines the store interface needed for external ID backfill.
type ExternalIDBackfillStore interface {
	// GetAllBooksCore returns the memdb-slim projection — the backfill loops
	// only read Core-safe fields (ITunesPersistentID, ID) off each book.
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	// GetAllBookFilesCoreIncludingRetired is the one batch read of book_file
	// rows the backfill makes (PERF-5). It replaces a GetBookFiles(bookID)
	// point read per book — under Pebble-direct that was one prefix iterator
	// per book, i.e. ~100k random reads on a production-sized library at every
	// boot. The Core projection carries the only three fields needed here
	// (BookID, FilePath, ITunesPersistentID).
	//
	// Retired rows are INCLUDED on purpose: a retired row is keyed under its
	// holder and keeps its PID as provenance, so its PID maps to the holder
	// (the same book the retire's external-ID reassignment names). The plain
	// GetAllBookFilesCore skips retired rows and would leave those PIDs
	// unmapped, so a later import would see them as brand-new tracks.
	GetAllBookFilesCoreIncludingRetired() ([]database.BookFileCore, error)
	BulkCreateExternalIDMappings(mappings []database.ExternalIDMapping) error
	GetSetting(key string) (*database.Setting, error)
	SetSetting(key, value, dataType string) error
}

// ExternalIDBackfillDoneKey accepts both legacy markers. Only stored book and file PIDs are backfilled now.
const ExternalIDBackfillDoneKey = "external_id_backfill_v4_done"

const (
	externalIDBackfillDoneFull      = "true"
	externalIDBackfillDoneBooksOnly = "books_only"
)

// backfillChunkSize bounds each BulkCreateExternalIDMappings write in the
// book pass and sets how often progress is reported. It is a slice stride
// over an in-memory snapshot, not a store page size.
const backfillChunkSize = 10000

// The phases of a resumable BackfillExternalIDs (walkresume.State.Phase).
const (
	phaseBooks = "books"
	phaseXML   = "xml"
)

// loadBackfillBooks enumerates the whole library in ONE store call (limit 0
// is unbounded on both store paths) instead of offset pages (PERF-5). Offset
// pages are each served from whichever memdb snapshot is current, and the
// reconciler swaps snapshots asynchronously: a swap, insert, or soft-delete
// between page N and N+1 shifts every position, silently skipping or
// repeating rows — and BackfillExternalIDs would then set its done flag over
// a library it never fully read. One call reads one consistent snapshot, so
// there is no cross-page window. This is the same fix reconcile's
// loadAllBooksCore applied to AssignOrphanVGs, which skipped 1 of 40 books in
// CI and reported success.
//
// It deliberately does not use GetAllBooksFullFrom's ID cursor, although
// that is the pager the PERF-5 TODO item names:
//   - Its memdb branch (the production default) walks ListBookIDs on every
//     page and then point-reads each book from Pebble with sidecar hydration
//     — ~one Pebble read per book, the exact per-book read pattern PERF-5
//     removed from this file, to fetch heavy fields nothing here reads (only
//     ID, Title and ITunesPersistentID are used, all Core-safe).
//   - On that branch an afterID that has vanished from the ID list (the
//     cursor book soft-deleted between pages) ends iteration with no error,
//     which would turn "skip a row" into "stop early and mark done".
//
// The cost is that the whole Core projection is resident at once rather than paged.
func loadBackfillBooks(store ExternalIDBackfillStore) ([]database.BookCore, error) {
	return store.GetAllBooksCore(0, 0)
}

// externalIDBackfillDone reports whether a previous BackfillExternalIDs run
// left the done flag in a state that makes another run redundant. A missing
// flag, an unreadable flag, or an unrecognised value all answer false: the
// safe direction is to run (the writes are idempotent), never to skip.
func externalIDBackfillDone(store ExternalIDBackfillStore) (bool, string) {
	setting, err := store.GetSetting(ExternalIDBackfillDoneKey)
	if err != nil {
		if !errors.Is(err, database.ErrSettingNotFound) {
			slog.Warn("external ID backfill: could not read done flag; running the backfill", "key", ExternalIDBackfillDoneKey, "err", err)
		}
		return false, ""
	}
	if setting == nil {
		return false, ""
	}
	switch setting.Value {
	case externalIDBackfillDoneFull, externalIDBackfillDoneBooksOnly:
		return true, setting.Value
	}
	return false, setting.Value
}

// BackfillExternalIDsOnce is the if-needed entry point: it runs
// BackfillExternalIDs only if no earlier run has recorded completion under
// ExternalIDBackfillDoneKey (see that constant for what "completion" means),
// and reports skipped=true when it did not run. Before this gate existed the
// full-library scan ran unconditionally at every server start (SQ-04). Boot
// reaches it through maintenance.external-id-backfill with
// {"if_needed": true}; an operator's run without that param calls
// BackfillExternalIDs directly, which ignores the flag.
func BackfillExternalIDsOnce(ctx context.Context, store ExternalIDBackfillStore, progress func(processed, total int, msg string), opts ...walkresume.Option) (skipped bool, err error) {
	if store == nil {
		return false, nil
	}
	if done, value := externalIDBackfillDone(store); done {
		slog.Info("External ID backfill v4 already complete; skipping", "key", ExternalIDBackfillDoneKey, "value", value)
		if progress != nil {
			progress(0, 0, "External ID backfill already complete; skipped")
		}
		return true, nil
	}
	return false, BackfillExternalIDs(ctx, store, progress, opts...)
}

// BackfillExternalIDs scans all books and creates external ID mappings for any
// book that has an iTunes PersistentID set. It ALWAYS runs — the done flag
// under ExternalIDBackfillDoneKey is written here after a fully successful
// pass but is only consulted by BackfillExternalIDsOnce (the boot path). The
// manual maintenance op calls this function directly so an operator's
// explicit request is never silently skipped. The writes are idempotent
// (BulkCreateExternalIDMappings ignores existing keys), so a rerun is safe.
//
// ctx is honored at every batch boundary AND between book entries so a
// shutdown signal aborts the backfill quickly. Without ctx-awareness this
// loop runs to completion (potentially minutes on a large library) and
// crashes with "pebble: closed" if the store closes mid-iteration. The
// caller passes the maintenance op's run context, which the registry
// cancels on shutdown before the store closes.
//
// progress is called once per backfillChunkSize-book chunk of the book pass,
// with the library size from the single snapshot read as total (the whole
// book list is in memory before the first chunk, so total is known).
func BackfillExternalIDs(ctx context.Context, store ExternalIDBackfillStore, progress func(processed, total int, msg string), opts ...walkresume.Option) error {
	if store == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	run := walkresume.Resolve(opts)

	slog.Info("Starting external ID backfill v4...", "resume_phase", run.Resume.Phase, "resume_cursor", run.Resume.Cursor)

	// PERF-5: one batch read of every book_file row, reduced to the
	// PID-bearing subset keyed by book ID (the holder, for a retired row),
	// replaces a per-book GetBookFiles
	// point read. The Core projection is memdb-slim, and only files that
	// actually carry a PID are retained, so the resident set is bounded by the
	// iTunes-linked file count rather than the whole table. Books are then
	// read in one snapshot (loadBackfillBooks) and walked in chunks that only
	// bound each bulk write and set the progress cadence — there is no store
	// read between chunks.
	if err := ctx.Err(); err != nil {
		slog.Info("external ID backfill canceled before file read", "err", err)
		return nil
	}
	allFiles, err := store.GetAllBookFilesCoreIncludingRetired()
	if err != nil {
		return fmt.Errorf("external ID backfill: read book files: %w", err)
	}
	// allFiles is dead after this loop; only the PID subset stays resident.
	//
	// A PID a live (non-retired) row carries belongs to that row's book, and a
	// retired row never claims it: BulkCreateExternalIDMappings keeps the first
	// mapping it sees for a key, so letting a retired row's holder come first in
	// snapshot order would map the PID to the holder and the next import would
	// link the track onto the wrong book. livePIDs (files here, books below)
	// is therefore known before any mapping is emitted. A PID only retired rows
	// carry maps to the lowest holder book ID, so the answer does not depend on
	// the order the store returned the rows in.
	filesByBook := make(map[string][]database.BookFileCore)
	livePIDs := make(map[string]struct{})
	retiredHolder := make(map[string]string)
	for _, f := range allFiles {
		if f.ITunesPersistentID == "" {
			continue
		}
		if f.Retired {
			if cur, ok := retiredHolder[f.ITunesPersistentID]; !ok || f.BookID < cur {
				retiredHolder[f.ITunesPersistentID] = f.BookID
			}
		} else {
			livePIDs[f.ITunesPersistentID] = struct{}{}
		}
		filesByBook[f.BookID] = append(filesByBook[f.BookID], f)
	}

	if err := ctx.Err(); err != nil {
		slog.Info("external ID backfill canceled before book read", "err", err)
		return nil
	}
	allBooks, err := loadBackfillBooks(store)
	if err != nil {
		// H7: a read failure here used to `break` silently, letting the
		// loop fall through to the track-PID pass and mark the whole
		// backfill "done" despite skipping the rest of the library.
		return fmt.Errorf("external ID backfill: read books: %w", err)
	}

	for i := range allBooks {
		if pid := allBooks[i].ITunesPersistentID; pid != nil && *pid != "" {
			livePIDs[*pid] = struct{}{}
		}
	}

	// The snapshot is walked in chunks only to bound each bulk write and to
	// report progress per chunk; there is no store read between chunks, so no
	// cross-page window. Per-book work is a map lookup and slice appends (no
	// I/O), so the walk stays sequential — the one write per chunk is the
	// only store call, and BulkCreateExternalIDMappings is a single batch.
	//
	// RESUME (04-P6): the snapshot is sorted by book ID, a stable order across
	// attempts, and a checkpoint after each chunk's write names the last book ID
	// of the chunk (Cursor) so a restart, or a yield before the run's deadline,
	// continues at the next book instead of rereading the library from the top.
	// A legacy XML checkpoint means the database pass was already durable.
	// The pass stays sequential on purpose: nothing in it is slow per book.
	// Sort a copy: the store may hand out a slice it shares with other readers.
	allBooks = slices.Clone(allBooks)
	sort.Slice(allBooks, func(i, j int) bool { return allBooks[i].ID < allBooks[j].ID })
	startBook := 0
	switch run.Resume.Phase {
	case phaseXML:
		startBook = len(allBooks)
	default:
		if run.Resume.Cursor != "" {
			startBook = sort.Search(len(allBooks), func(i int) bool { return allBooks[i].ID > run.Resume.Cursor })
		}
	}
	backfilled := run.Resume.Mappings
	booksScanned := startBook
	for start := startBook; start < len(allBooks); start += backfillChunkSize {
		if err := ctx.Err(); err != nil {
			slog.Info("external ID backfill canceled between chunks after mappings", "books_scanned", booksScanned, "backfilled", backfilled, "err", err)
			return nil
		}
		books := allBooks[start:min(start+backfillChunkSize, len(allBooks))]

		// Accumulate per-chunk so we can flush with a single bulk write rather
		// than one CreateExternalIDMapping call per book/file (PERF-5).
		var batch []database.ExternalIDMapping
		for _, book := range books {
			if err := ctx.Err(); err != nil {
				slog.Info("external ID backfill canceled mid-batch after mappings", "backfilled", backfilled, "err", err)
				return nil
			}
			// Book-level PID
			if book.ITunesPersistentID != nil && *book.ITunesPersistentID != "" {
				batch = append(batch, database.ExternalIDMapping{
					Source:     "itunes",
					ExternalID: *book.ITunesPersistentID,
					BookID:     book.ID,
				})
			}

			// BookFile-level PIDs (catches split books, multi-file books, etc.)
			// — served from the single batch read above (PERF-5); only
			// PID-bearing files were retained, so no per-file filter is needed.
			for _, f := range filesByBook[book.ID] {
				if f.Retired {
					if _, live := livePIDs[f.ITunesPersistentID]; live || retiredHolder[f.ITunesPersistentID] != book.ID {
						continue // a live row owns this PID, or another holder is its retired owner
					}
				}
				batch = append(batch, database.ExternalIDMapping{
					Source:     "itunes",
					ExternalID: f.ITunesPersistentID,
					BookID:     book.ID,
					FilePath:   f.FilePath,
					Provenance: "backfill_v4",
				})
			}
		}
		if len(batch) > 0 {
			if err := store.BulkCreateExternalIDMappings(batch); err != nil {
				return fmt.Errorf("external ID backfill: bulk write after %d books: %w", booksScanned, err)
			}
			backfilled += len(batch)
		}
		booksScanned += len(books)
		if progress != nil {
			progress(booksScanned, len(allBooks), fmt.Sprintf("Backfilling external IDs: %d books scanned (%d mappings written)", booksScanned, backfilled))
		}
		if run.Checkpoint != nil {
			run.Checkpoint(walkresume.State{
				Phase: phaseBooks, Cursor: books[len(books)-1].ID,
				Processed: booksScanned, Mappings: backfilled,
			})
			if run.YieldDue != nil && run.YieldDue() {
				backfillYieldLog.Info("external ID backfill yielding after a checkpoint, books_scanned=%d", booksScanned)
				return walkresume.ErrYield
			}

		}
	}
	if ctx.Err() != nil {
		return nil
	}
	// Preserve the old marker semantics for a rollback to an XML-capable build.
	if err := store.SetSetting(ExternalIDBackfillDoneKey, externalIDBackfillDoneBooksOnly, "string"); err != nil {
		slog.Warn("external ID backfill complete but could not record done flag; next boot will rerun", "key", ExternalIDBackfillDoneKey, "err", err)
	}
	return nil
}
