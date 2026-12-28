// file: internal/plugins/maintenance/tag_backfill.go
// guid: 1f6b3d28-9a47-4c50-8e21-7b0c4a9d6e35

// Package maintenance — op maintenance.tag-backfill.
//
// Lossless tag capture for EXISTING BookFiles. New imports now record every tag
// (Metadata.AllTags -> BookFile.RawTags) and the real track/disc position, but rows
// imported before that change carry nil RawTags and often a positional-only
// TrackNumber. This op reads each file's tags and backfills RawTags (+ Title when
// empty) so the full provenance is recoverable everywhere — the "eventually for
// everything" half of the lossless-capture design. Dry-run by default; reads files
// only and writes DB rows only.
//
// Track/disc guard: a row's positional TrackNumber is usually right, and many
// audiobook rips tag every file "1", "1/1", or repeat numbers. Tag track/disc
// numbers therefore replace the stored ones only when they are distinct across
// EVERY file of the book and either every file or no file carries a disc number
// (see judgeTagPositions); otherwise the op fills RawTags
// (and an empty Title) and leaves the order alone. When a book is accepted, EVERY
// file of it is moved to its tag position, siblings included, so a book is never
// left half in tag numbering and half in positional numbering.

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/tasks"
)

// tagBackfillWriteBatchSize is the row count at which pending rows are flushed
// through one BatchUpsertBookFiles call. Batches end on book boundaries, so a
// batch may exceed this by at most one book. 250, not 1000: a full row can carry
// a ~230 KB AcoustIDFingerprint, so 1000 rows is ~230 MB in one batch. A var (not
// a const) so tests can shrink it to exercise the multi-batch path.
var tagBackfillWriteBatchSize = 250

// tagBackfillMaxRowsPerWrite caps the rows of one BatchUpsertBookFiles call. The
// call holds the write stripe of every row it rewrites for its whole staging pass
// (BatchUpsertBookFiles, lockBookFiles), and a row's stripe is one of 256, so n
// rows hold about 256*(1-e^(-n/256)) of them: a 250-row batch held ~160 stripes
// (63%), stalling every single-row fingerprint, transcript and scan write
// library-wide for the pass. A call of at most this many rows holds at most this
// many stripes (rows >= distinct stripes). Chunks end on book boundaries (see
// tagBackfillWriteChunk), so one book with more rows than the cap is written
// whole. A var so tests can shrink it.
var tagBackfillMaxRowsPerWrite = 32

// tagBackfillWriteChunk returns how many of pending's leading rows to hand to one
// BatchUpsertBookFiles call: whole books only, at most maxRows rows, and at least
// the first book (a book larger than maxRows is never split: its siblings are
// renumbered together, and a half-written book would show a mixed numbering to
// readers between the two calls). pending holds each book's rows contiguously,
// since a book is enqueued whole.
func tagBackfillWriteChunk(pending []*database.BookFile, maxRows int) int {
	if len(pending) == 0 {
		return 0
	}
	end := 0 // end of the last whole book that fits
	for i := 0; i < len(pending); {
		j := i
		for j < len(pending) && pending[j].BookID == pending[i].BookID {
			j++
		}
		if end > 0 && j > maxRows {
			break
		}
		end = j
		i = j
	}
	return end
}

// tagReadTimeout bounds one file's tag read. metadata.ExtractMetadata falls back
// to TagLib running in WASM, which takes no context and cannot be interrupted, so
// one malformed file (or a stuck mount) could hold its book -- and with it the
// op's progress -- forever; the stuck-op watchdog then kills the op and the
// whole run's result is lost (prod, 2026-09-13). 60s is far above any healthy
// tag read (milliseconds locally, seconds on a slow mount): it converts a hang
// into a per-file read error, it does not police slow files. A var, not a
// const, so tests can reach the timeout arm without a file that really hangs.
var tagReadTimeout = 60 * time.Second

// tagReadMaxAbandoned caps how many of ONE run's timed-out tag reads may still
// be running. A read that times out is abandoned, not stopped (see
// library.Call): its goroutine finishes whenever the parser or the kernel lets
// go, or leaks for the life of the process. Past this many at once, something
// systemic is wrong (a dead mount, a parser bug hit by a whole class of files)
// and continuing would only pile up goroutines, so the run fails loudly instead.
//
// Per run, not process-wide: a read that never returns never decrements, so a
// process-wide cap would leave every later run failing on its first timeout
// until a restart. Reads still stuck from earlier runs are reported instead
// (tagReadsAbandoned). A var for tests.
var tagReadMaxAbandoned int64 = 8

// Trade-off: the cap and the bound only catch reads that HANG. A read that is
// merely slow (returns after 45s, say) is neither timed out nor abandoned, and
// every file stamps liveness, so a book of slow files -- or a whole library on
// a slow mount -- no longer trips the 5-minute stuck check. It runs until the
// op's own Timeout (120 minutes, tagBackfillDef) instead. That is the intended
// side of the trade: the stuck check killed a working run and lost its result,
// while a slow run still ends at Timeout with its summary logged.
//
// tagReadsAbandoned is a process-wide gauge of abandoned tag reads whose
// goroutine has not yet returned, across every run. It gates nothing; a run
// logs it at start when non-zero, since those goroutines are still held.
var tagReadsAbandoned atomic.Int64

// tagStat is os.Stat, a seam so tests can make the stat hang. The worker reads
// it once per file before starting the bounded call, so an abandoned goroutine
// never reads the package variable a test may be restoring.
var tagStat = os.Stat

// errTagFileMissing marks a file that os.Stat could not find (a missing row,
// not a read error).
var errTagFileMissing = errors.New("file missing on disk")

type tagBackfillParams struct {
	// DryRun defaults to TRUE when omitted (opmode.ResolveDryRun): a request
	// that states no mode is a preview. dry_run is accepted as an alias, and
	// sending both with different values is refused rather than guessed.
	DryRun      *bool `json:"dryRun,omitempty"`
	DryRunSnake *bool `json:"dry_run,omitempty"`
	// Force re-reads tags even for files that already have RawTags (e.g. after a
	// capture-logic change). Default false: only files missing RawTags are touched.
	Force bool `json:"force"`
	// Limit caps the number of files processed in one run (0 = no cap). Useful for
	// a bounded first pass over a large library.
	Limit int `json:"limit"`
}

// tagBackfillBook is one unit of work: a book and the rows of it (from the
// examined slice) that need a tag backfill.
type tagBackfillBook struct {
	bookID string
	rows   []database.BookFileCore
}

// judgeTagPositions resolves every file of a book to its tag position and hands
// the book to metadata.JudgeTagPositions, the one copy of the track/disc guard
// (the scanner calls it at import too). It looks at EVERY file of the book
// (full, from GetBookFiles), not just the rows being fixed: a file freshly read
// this run contributes its tag reading (readings[ID]); any other file
// contributes the position parsed from its stored RawTags. A file with no known
// tag track number — missing on disk, unreadable, untagged, never captured, or
// outside a Limit window — makes the book "not distinct" and is refused; see
// metadata.JudgeTagPositions for the distinctness and mixed-disc rules. Rows
// with no BookID have no book to be ordered within and are refused as
// "missing".
//
// On accept it returns every file's placement, keyed by file ID, so the caller
// can move the whole book — siblings included — to its tag positions.
func judgeTagPositions(bookID string, full []database.BookFile, readings map[string]metadata.Metadata) (metadata.TagVerdict, string, map[string]metadata.TagPlacement) {
	if bookID == "" {
		return metadata.TagRefuseMissing, "no book id", nil
	}
	keys := make([]string, len(full))
	placements := make([]metadata.TagPlacement, len(full))
	for i := range full {
		keys[i] = full[i].ID
		if m, ok := readings[full[i].ID]; ok {
			placements[i] = metadata.PlacementFromMetadata(m)
			continue
		}
		p := &placements[i]
		p.Track, p.TrackTotal, p.Disc, p.DiscTotal = metadata.TrackDiscFromTags(full[i].RawTags.Map())
	}
	return metadata.JudgeTagPositions(keys, placements)
}

// tagBackfillHelp is the def's Description, which the native kind carries as its
// Help.
const tagBackfillHelp = "Reads each BookFile's audio tags and backfills the lossless RawTags map (and an " +
	"empty title) for rows imported before lossless capture. Tag track/disc numbers replace the " +
	"stored ones only when they are distinct across every file of the book and either every file " +
	"or no file carries a disc number, and then for every file of that book. Files missing on " +
	"disk are skipped. Default dry-run previews counts; set " +
	"dryRun=false to apply."

// tagBackfillKind is rule R3's kind for the def below.
const tagBackfillKind = tasks.Kind("books.maintenance.tag-backfill")

// tagBackfillStore is the reads the pass makes.
type tagBackfillStore interface {
	GetAllBookFilesCore() ([]database.BookFileCore, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
}

// tagBackfillWriter is the one write: a batch of file rows.
type tagBackfillWriter interface {
	BatchUpsertBookFiles(files []*database.BookFile) error
}

// tagBackfillEnv is what the core takes from its shell.
type tagBackfillEnv struct {
	t6g7Env
	Store  tagBackfillStore
	Writer tagBackfillWriter
}

// tagBackfillHeadWorkers is HEAD's pool size: four workers per core, as HEAD's
// RunItems ran it, with no upper bound. The HEAD shell keeps this raw count
// (t6g7ItemsOptions.HeadWorkers); the native pool takes tagBackfillParallelism,
// which tasks.Fixed clamps at tasks.MaxFixed (a native-only difference on a host
// with more than 16 logical CPUs, recorded in seams.d/F5-12.md).
func tagBackfillHeadWorkers() int { return runtime.NumCPU() * 4 }

// tagBackfillParallelism is the native op's concurrency: tag reads wait on the
// disk, so four workers per core, up to the kernel's cap. Each worker takes a
// whole book, so no two touch the same rows; the row writes are batched behind
// one lock.
func tagBackfillParallelism() tasks.Parallelism {
	return tasks.Fixed(min(tagBackfillHeadWorkers(), tasks.MaxFixed), "tag reads wait on the disk, so four workers per core (up to the kernel cap); each worker takes a whole book and the row writes are batched behind one lock")
}

// tagBackfillNative is the native kind. Preview is the dry run HEAD's default
// was; Live writes the rows. force and limit stay params.
func (p *Plugin) tagBackfillNative(deps t6g7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t6g7Common(tagBackfillKind, sched)
	c.Title = "Backfill lossless file tags (RawTags + track/disc)"
	c.Help = tagBackfillHelp
	// Each batch is written with its books held (internal/booklock), so the
	// kind runs beside the scan and waits only for the books it is writing.
	// PreviewReads: the dry run is measured to write nothing
	// (maintenance_previews_write_nothing_test.go).
	c.Effects = tasks.Writes(t6g7Res(t6WriterResources["BatchUpsertBookFiles"]...)...).PerItem(t6g3Res(bookres.Books), t6g3Res(bookres.MetadataCache), t6g3Res(bookres.Indexes)).PreviewReads()
	// FromZero after a restart: rows that already have RawTags are skipped (unless
	// force), and the writes are set-values, so a re-run pays only for undone files.
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = tasks.Key("books.maintenance.tag-backfill")
	c.Timeout = 120 * time.Minute
	return tasks.Task(tagBackfillKind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			params, err := t6g7DecodeNative[tagBackfillParams](tagBackfillKind, raw)
			if err != nil {
				return struct{}{}, err
			}
			if err := t6g7NeedDep(tagBackfillKind, "Store", deps.Store != nil); err != nil {
				return struct{}{}, err
			}
			live := rc.Mode() == tasks.ModeLive
			env := tagBackfillEnv{t6g7Env: t6g7NativeEnv(rc), Store: deps.Store}
			if live {
				w, err := t6g7NewWriter(tagBackfillKind, deps, rc)
				if err != nil {
					return struct{}{}, err
				}
				env.Writer = w
			}
			return struct{}{}, tagBackfillCore(rc.Context(), !live, params, env)
		},
	})
}

// tagBackfillCore is the body of runTagBackfill; dryRun is the mode, decided by
// the shell, and only params.Force and params.Limit are read from params.
func tagBackfillCore(ctx context.Context, dryRun bool, params tagBackfillParams, env tagBackfillEnv) error {
	if env.Store == nil {
		return fmt.Errorf("database not initialized")
	}
	if dryRun {
		env.Log(slog.LevelInfo, "DRY RUN — no changes will be written")
	}
	if n := tagReadsAbandoned.Load(); n > 0 {
		env.Log(slog.LevelWarn, fmt.Sprintf(
			"%d tag reads abandoned by earlier runs are still running (goroutines held until they return or the process restarts); this run starts its own cap at 0", n))
	}
	// runAbandoned is this run's count for the tagReadMaxAbandoned cap.
	var runAbandoned atomic.Int64

	files, err := env.Store.GetAllBookFilesCore()
	if err != nil {
		return fmt.Errorf("GetAllBookFilesCore: %w", err)
	}
	total := len(files)

	// Limit caps how many files are EXAMINED: only the first Limit files (in
	// GetAllBookFilesCore order) are candidates at all. It never narrows the
	// distinctness denominator — each book is still judged against its full
	// GetBookFiles list, so a book cut by the window is refused rather than
	// judged on a partial view.
	items := files
	if params.Limit > 0 && params.Limit < total {
		items = files[:params.Limit]
	}
	examined := len(items)

	// Group candidate rows by book so a whole book is judged before any of its
	// rows is written. The skip checks here need no I/O.
	var books []tagBackfillBook
	bookIdx := make(map[string]int)
	for _, f := range items {
		if f.RawTags != "" && !params.Force {
			continue
		}
		if f.FilePath == "" {
			continue
		}
		i, ok := bookIdx[f.BookID]
		if !ok {
			i = len(books)
			bookIdx[f.BookID] = i
			books = append(books, tagBackfillBook{bookID: f.BookID})
		}
		books[i].rows = append(books[i].rows, f)
	}
	env.Progress(0, len(books), fmt.Sprintf("Reading tags: %d files examined, %d books with rows to check…", examined, len(books)))

	// Counters and examples: written by every worker and read by Label (which
	// run_items.go calls inside worker goroutines), so all access holds mu.
	//
	// Every row the op decides to write lands in exactly one of three counters:
	// readTagTracks (read this run, took its tag position), readRawOnly (read this
	// run, RawTags/Title only), or siblingsRenumbered (not read this run, moved to
	// the position its stored RawTags state because its book was accepted). Their
	// sum is judgedRows, which is what an apply writes: wrote + notWritten ==
	// judgedRows. missing/readErr count candidate rows NOT written for that
	// reason; a missing or unreadable candidate that its accepted book renumbers
	// from stored RawTags counts only under siblingsRenumbered.
	var (
		mu                                     sync.Mutex
		missing, readErr                       int
		readTagTracks, readRawOnly             int
		siblingsRenumbered                     int
		refusedDup, refusedMissing, refusedMix int
		examples                               = make([]string, 0, 5)
		refusedExamples                        = make([]string, 0, 5)
	)

	// Bounded writes: each finished book's rows are appended to pending as one
	// unit, and pending is flushed WHOLE once it reaches tagBackfillWriteBatchSize,
	// so every batch ends on a book boundary (exceeding the size by at most one
	// book) and memory holds about one batch instead of every hydrated row in the
	// library. wmu guards pending/written/writeErr AND serializes the
	// BatchUpsertBookFiles call, so the op never depends on that call being
	// goroutine-safe. It is separate from mu so a batch write never stalls counter
	// updates or progress labels. After the first failed write nothing more is
	// written: later books are refused with the same error, and every judged row
	// that does not reach the store (the failed batch and every book enqueued
	// after it) is counted in notWritten, so written + notWritten covers every
	// judged row.
	//
	// Each chunk is written with its books held (internal/booklock, one Hold
	// for the chunk's books), so the scan and other writers of those books wait
	// for that one write and nothing else waits for the run. A book was judged
	// on rows read before the hold, so under it the book's rows are read again
	// and compared with the rows it was judged on (judgedFrom): a book whose rows
	// changed, or that was deleted, meanwhile is not written (its rows count in
	// notWritten and in staleRows) and the next run judges it again.
	var (
		wmu        sync.Mutex
		pending    []*database.BookFile
		judgedFrom = map[string]database.BookFile{}
		written    int
		notWritten int
		staleRows  int
		staleBooks []string
		writeErr   error
	)
	// lockCtx is the flush's lock wait: not cancelled with the run, because the
	// flush after a cancel still writes the books judged in full (below).
	lockCtx := context.WithoutCancel(ctx)
	// revalidate drops from chunk every book whose stored rows differ from the
	// rows it was judged on, and returns what is left. Called with the chunk's
	// books held.
	revalidate := func(chunk []*database.BookFile) []*database.BookFile {
		kept := make([]*database.BookFile, 0, len(chunk))
		for i := 0; i < len(chunk); {
			j := i
			for j < len(chunk) && chunk[j].BookID == chunk[i].BookID {
				j++
			}
			book := chunk[i:j]
			current, err := env.Store.GetBookFiles(book[0].BookID)
			same := err == nil
			if same {
				byID := make(map[string]database.BookFile, len(current))
				for _, r := range current {
					byID[r.ID] = r
				}
				for _, u := range book {
					cur, ok := byID[u.ID]
					if !ok || !reflect.DeepEqual(cur, judgedFrom[u.ID]) {
						same = false
						break
					}
				}
			}
			if same {
				kept = append(kept, book...)
			} else {
				notWritten += len(book)
				staleRows += len(book)
				if len(staleBooks) < 5 {
					staleBooks = append(staleBooks, book[0].BookID)
				}
			}
			for _, u := range book {
				delete(judgedFrom, u.ID)
			}
			i = j
		}
		return kept
	}
	flushLocked := func() error {
		if writeErr != nil {
			return writeErr
		}
		// pending holds only whole books. Each call writes whole books only
		// (tagBackfillWriteChunk), so every batch ends on a book boundary, and at
		// most tagBackfillMaxRowsPerWrite rows (barring one oversized book), so a
		// call holds a bounded number of file stripes instead of ~160 of 256.
		for len(pending) > 0 {
			n := tagBackfillWriteChunk(pending, tagBackfillMaxRowsPerWrite)
			ids := make([]string, 0, n)
			for _, u := range pending[:n] {
				ids = append(ids, u.BookID)
			}
			release, lerr := booklock.Hold(lockCtx, ids...)
			if lerr != nil {
				writeErr = fmt.Errorf("lock the books of a batch of %d rows (%d rows written before it): %w", n, written, lerr)
				notWritten += len(pending)
				pending = nil
				return writeErr
			}
			chunk := revalidate(pending[:n])
			if len(chunk) == 0 {
				release()
				pending = pending[n:]
				continue
			}
			err := env.Writer.BatchUpsertBookFiles(chunk)
			release()
			if err != nil {
				// One deleted book refuses only its own rows; the rest of the
				// batch IS written. Count both and keep going.
				if refused, ok := errors.AsType[*database.BookFileRowsRefusedError](err); ok {
					written += refused.Committed
					notWritten += len(refused.RefusedFileIDs)
					// Two different causes, worded differently: a deleted book or
					// row, or a row other writers kept changing (the scan's own
					// upserts, a create claiming its iTunes ID), which is busy, not
					// gone, and is picked up by the next run.
					cause := "their book or the row itself was deleted during the run"
					if errors.Is(err, database.ErrBookFileConflict) {
						cause = "other writers kept changing the row while it was being written (it still exists; the next run picks it up)"
					}
					env.Log(slog.LevelWarn, fmt.Sprintf(
						"%d row(s) not written: %s (missing books %v, reason by row %v); %d rows of the batch written",
						len(refused.RefusedFileIDs), cause, refused.MissingBookIDs, refused.Reasons, refused.Committed))
					pending = pending[n:]
					continue
				}
				writeErr = fmt.Errorf("batch write of %d rows failed (%d rows written before it): %w", len(chunk), written, err)
				notWritten += len(chunk) + len(pending) - n
				pending = nil
				return writeErr
			}
			written += len(chunk)
			pending = pending[n:]
		}
		pending = nil // release the flushed rows
		return nil
	}
	enqueue := func(rows []*database.BookFile, judged []database.BookFile) error {
		wmu.Lock()
		defer wmu.Unlock()
		if writeErr != nil {
			notWritten += len(rows)
			return writeErr
		}
		byID := make(map[string]database.BookFile, len(judged))
		for _, f := range judged {
			byID[f.ID] = f
		}
		for _, u := range rows {
			judgedFrom[u.ID] = byID[u.ID]
		}
		pending = append(pending, rows...)
		if len(pending) >= tagBackfillWriteBatchSize {
			return flushLocked()
		}
		return nil
	}

	// Work is partitioned by BookID: every candidate row of a book is in exactly
	// one tagBackfillBook, and RunItems hands each item to exactly one worker, so
	// two workers can never judge or write the same book (or the same row) —
	// including the sibling rows an accepted book renumbers.
	// Per-book work is I/O bound (stat + tag read per file), so the pool is sized
	// like path_repair_resolver.go: NumCPU()*4.
	runErr := env.Items(ctx, tagBackfillParallelism(), len(books), t6g7ItemsOptions{
		HeadWorkers:   tagBackfillHeadWorkers(),
		ProgressTotal: len(books),
		// The label reads the running tallies, so only HEAD's pool carries it.
		Label: func(i, t int) string {
			mu.Lock()
			defer mu.Unlock()
			return fmt.Sprintf("book %d/%d (%d files examined) — %d rows judged (%d read took tag tracks, %d read RawTags-only, %d siblings renumbered), books refused %d dup / %d missing-number / %d mixed-disc, %d missing, %d read-err",
				i, t, examined, readTagTracks+readRawOnly+siblingsRenumbered, readTagTracks, readRawOnly, siblingsRenumbered,
				refusedDup, refusedMissing, refusedMix, missing, readErr)
		},
	}, func(ctx context.Context, i int) error {
		b := books[i]
		readings := make(map[string]metadata.Metadata, len(b.rows))
		var bMissing, bReadErr int
		// Candidates skipped as missing on disk (true) or unreadable (false). With
		// force=true such a row can carry stored RawTags; if its book is accepted it
		// is renumbered as a sibling below and moved out of bMissing/bReadErr, so
		// each row lands in exactly one counter.
		skipped := make(map[string]bool)
		// countBook folds this book's missing/unreadable rows into the op totals
		// on every path that gives up on the book before the judge.
		countBook := func() {
			mu.Lock()
			missing += bMissing
			readErr += bReadErr
			mu.Unlock()
		}
		for j, f := range b.rows {
			// Liveness inside a book. RunItems reports progress only when a whole
			// book returns, and one book can hold well over a thousand files, so
			// a healthy op read for 5 minutes without a single progress stamp and
			// the watchdog killed it as stuck (prod, 2026-09-13, at book
			// 48,747/48,749). Stamp once per finished file: TouchLiveness writes
			// nothing and leaves RunItems' current/total alone, and it follows a
			// real read (each bounded by tagReadTimeout), so a genuinely wedged
			// book still goes quiet and still gets caught.
			if j > 0 {
				env.Touch()
			}
			// Zero DB writes (Reporter.SetCurrentItem), so per file is fine: it
			// shows which file of which book a long book is on.
			env.SetItem(fmt.Sprintf("book %s: file %d/%d %s",
				b.bookID, j+1, len(b.rows), filepath.Base(f.FilePath)))
			if err := ctx.Err(); err != nil {
				// The book is abandoned unjudged, but the rows already found
				// missing or unreadable were still found so: count them, or the
				// summary after a cancel under-reports both.
				countBook()
				return err
			}
			// Stat and tag read are ONE bounded unit per file. A stat on a dead
			// mount blocks forever just like a WASM read, and an unbounded one
			// here would hold this worker past the watchdog's cancel: RunItems
			// waits on every worker (run_items.go wg.Wait), so the op would never
			// return at all.
			path, stat := f.FilePath, tagStat
			meta, merr := library.Call(ctx, tagReadTimeout, func() (metadata.Metadata, error) {
				if _, statErr := stat(path); statErr != nil {
					return metadata.Metadata{}, fmt.Errorf("%w: %v", errTagFileMissing, statErr)
				}
				return metadata.ExtractMetadata(path, nil)
			}, &runAbandoned, &tagReadsAbandoned)
			if errors.Is(merr, errTagFileMissing) {
				bMissing++
				skipped[f.ID] = true
				continue
			}
			if merr != nil {
				timedOut := errors.Is(merr, library.ErrTimeout)
				if !timedOut && ctx.Err() != nil {
					// Canceled mid-read: same as the cancel check above.
					countBook()
					return ctx.Err()
				}
				bReadErr++
				skipped[f.ID] = false
				if timedOut {
					env.Log(slog.LevelWarn,
						fmt.Sprintf("stat+tag read of %s exceeded %v; counted as a read error, book continues (read abandoned, still running)",
							logger.SanitizeLogValue(path), tagReadTimeout),
						slog.String("book_id", b.bookID), slog.String("file_id", f.ID))
					if n := runAbandoned.Load(); n >= tagReadMaxAbandoned {
						// ErrModeFail (RunItems' default, not overridden below)
						// cancels every remaining book on this error; complete
						// books already judged are still flushed after RunItems.
						countBook()
						return fmt.Errorf("%d of this run's timed-out tag reads are still running (cap %d); failing rather than abandoning more goroutines -- check the mount and the files named in the WARN logs",
							n, tagReadMaxAbandoned)
					}
				}
				continue
			}
			if len(meta.AllTags) == 0 {
				continue // nothing capturable
			}
			readings[f.ID] = meta
		}
		env.Touch() // the last file's read finished
		if len(readings) == 0 {
			countBook()
			return nil
		}

		// Hydrate the full rows once per book and mutate/write THOSE — never a
		// hand-built BookFile{} from Core fields, which would wipe the stored
		// fingerprint. BatchUpsertBookFiles' preserve-on-empty guard also covers
		// this, but hydrating keeps the write self-contained rather than relying
		// on that guard for correctness. See
		// docs/audits/2026-07-05-updatebookfile-memdb-writeback-fingerprint-wipe.md.
		// The same list is the distinctness denominator: every file of the book.
		full, herr := env.Store.GetBookFiles(b.bookID)
		env.Touch() // a whole book's rows hydrated
		if herr != nil {
			mu.Lock()
			missing += bMissing
			readErr += bReadErr + len(readings)
			mu.Unlock()
			return nil
		}

		verdict, why, placements := judgeTagPositions(b.bookID, full, readings)
		take := verdict == metadata.TagTakePositions

		updates := make([]*database.BookFile, 0, len(full))
		found, bSiblings := 0, 0
		for j := range full {
			meta, ok := readings[full[j].ID]
			if !ok {
				// A sibling not read this run. On accept it is moved to its tag
				// position too: leaving it on its old positional numbers while the
				// rows read this run take tag numbers would mix two numbering
				// schemes in one book (e.g. disc 0 tracks 1-10 next to a recovered
				// file at disc 1 track 3) and scramble the order on a later run.
				if take {
					sib := full[j]
					if metadata.ApplyTagPlacement(&sib, placements[sib.ID]) {
						bSiblings++
						updates = append(updates, &sib)
						if wasMissing, ok := skipped[sib.ID]; ok {
							if wasMissing {
								bMissing--
							} else {
								bReadErr--
							}
						}
					}
				}
				continue
			}
			found++
			updated := full[j] // copy of the full hydrated row
			updated.RawTags = database.NewFileTags(meta.AllTags)
			if take {
				metadata.ApplyTagPlacement(&updated, placements[updated.ID])
			}
			if updated.Title == "" && meta.Title != "" {
				updated.Title = meta.Title
			}
			updates = append(updates, &updated)
		}
		// A candidate absent from its own book's hydrated list cannot be written
		// safely; count it as a read error, as before.
		bReadErr += len(readings) - found
		bRead := len(updates) - bSiblings

		mu.Lock()
		missing += bMissing
		readErr += bReadErr
		siblingsRenumbered += bSiblings
		if take {
			readTagTracks += bRead
		} else {
			readRawOnly += bRead
			if bRead > 0 {
				switch verdict {
				case metadata.TagRefuseDuplicate:
					refusedDup++
				case metadata.TagRefuseMixedDisc:
					refusedMix++
				default:
					refusedMissing++
				}
				if len(refusedExamples) < 5 {
					refusedExamples = append(refusedExamples, fmt.Sprintf("book %s (%s)", b.bookID, why))
				}
			}
		}
		for _, u := range updates {
			if len(examples) >= 5 {
				break
			}
			examples = append(examples, fmt.Sprintf("%s(%d tags,disc %d trk %d)", u.ID, u.RawTags.Len(), u.DiscNumber, u.TrackNumber))
		}
		mu.Unlock()

		if dryRun || len(updates) == 0 {
			return nil
		}
		return enqueue(updates, full)
	})

	// RunItems has returned, so every worker has finished (run_items.go waits on
	// its WaitGroup) and pending holds only complete books. Flush them even when
	// the run was canceled or failed: those books were judged in full, and
	// dropping them would only force a re-read next run. After a failed write
	// nothing more is written; the failed batch and every book enqueued after it
	// are counted in notWritten (by flushLocked/enqueue), so the note and summary
	// account for every judged row: written + notWritten == judged-rows.
	stopNote := ""
	if !dryRun {
		wmu.Lock()
		n := len(pending)
		ferr := flushLocked()
		writtenNow, notWrittenNow := written, notWritten
		writeFailed := writeErr != nil
		wmu.Unlock()
		if runErr != nil || ferr != nil {
			flushed := n
			if ferr != nil {
				flushed = 0
			}
			stopNote = fmt.Sprintf(" | stopped early: flushed %d pending rows of complete books; %d rows written in total",
				flushed, writtenNow)
			// Only a failed write leaves judged rows unwritten. A plain cancel
			// must not read as one.
			if writeFailed {
				stopNote += fmt.Sprintf(", %d judged rows not written after a write error", notWrittenNow)
			}
			env.Log(slog.LevelWarn, "tag backfill stopping early:"+stopNote)
		}
		if runErr == nil && ferr != nil {
			runErr = ferr
		}
	}

	wmu.Lock()
	writtenTotal, notWrittenTotal := written, notWritten
	staleTotal, staleSample := staleRows, slices.Clone(staleBooks)
	wmu.Unlock()
	if staleTotal > 0 {
		env.Log(slog.LevelInfo, fmt.Sprintf(
			"%d row(s) not written: their book's rows changed or the book was deleted between the tag read and the write (e.g. books %v); the next run judges them again",
			staleTotal, staleSample))
	}
	mu.Lock()
	verb := "would backfill"
	if !dryRun {
		verb = fmt.Sprintf("wrote %d rows; not-written=%d", writtenTotal, notWrittenTotal)
	}
	judgedRows := readTagTracks + readRawOnly + siblingsRenumbered
	summary := fmt.Sprintf("examined=%d books=%d %s judged-rows=%d read-took-tag-tracks=%d read-rawtags-only=%d siblings-renumbered=%d "+
		"books-refused-duplicate=%d books-refused-missing=%d books-refused-mixed-disc=%d missing-on-disk=%d read-errors=%d | e.g. %s | refused e.g. %s%s",
		examined, len(books), verb, judgedRows, readTagTracks, readRawOnly, siblingsRenumbered,
		refusedDup, refusedMissing, refusedMix, missing, readErr,
		strings.Join(examples, ", "), strings.Join(refusedExamples, ", "), stopNote)
	mu.Unlock()
	env.Log(slog.LevelInfo, summary)
	env.Progress(len(books), len(books), summary)
	if runErr != nil {
		return fmt.Errorf("parallel tag backfill: %w", runErr)
	}
	if dryRun {
		env.summary(fmt.Sprintf("%d files checked for tags in preview", examined))
	} else {
		env.summary(tagBackfillRunSummary(writtenTotal, notWrittenTotal))
	}
	return nil
}

func tagBackfillRunSummary(written, skipped int) string {
	return fmt.Sprintf("%d tag records written, %d skipped", written, skipped)
}
