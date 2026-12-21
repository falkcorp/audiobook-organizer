// file: internal/plugins/acoustid/lsh_backfill.go
// guid: 2c4d6e80-3b5a-4f9c-9b1d-7e8f0a2b4c6d

package acoustid

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// lshBackfillKind is rule R3's native kind for acoustid.lsh-backfill.
const lshBackfillKind = tasks.Kind("books.acoustid.lsh-backfill")

// lshBackfillHelp is the definition's description, HEAD's and the native kind's
// Help (rule R5: verbatim).
const lshBackfillHelp = "Walks every BookFile and populates the fpidx LSH index for rows that have a stored AcoustIDFingerprint but no fpidx_meta entry. Idempotent."

// lshBackfillEnv is what the lsh-backfill core takes from its shell (rules R2
// and R10): reads through Store, the one write through Writer.
type lshBackfillEnv struct {
	kindEnv
	Store  kindStore
	Writer kindWriter
}

// lshBackfillResult is the native run's result: the tallies HEAD logged and put
// in its closing message. HEAD stored no result, so its shell drops it.
type lshBackfillResult struct {
	Total                 int `json:"total"`
	Indexed               int `json:"indexed"`
	SkippedNoFingerprint  int `json:"skipped_no_fingerprint"`
	SkippedAlreadyIndexed int `json:"skipped_already_indexed"`
	Failed                int `json:"failed"`
	// Gone counts rows deleted between the listing and their re-save under
	// the book's lock.
	Gone int `json:"gone,omitempty"`
}

// lshBackfillParallelism is the item pool (rule R4): HEAD's
// RunItemsOptions.Concurrency is runtime.NumCPU() (lshBackfillConcurrency), one
// DB read plus one DB write per row with the index hook's CPU in the write.
func lshBackfillParallelism() tasks.Parallelism { return tasks.CPU() }

// lshIndexChecker is satisfied by any store that can answer "do I already
// have an LSH index row for this BookFile?". The PebbleStore agent on the
// sibling branch is adding this method; until it ships, the type assertion
// just fails and we fall through to the unconditional rewrite path. Either
// way the op is idempotent — UpdateBookFile delete-then-writes the index.
type lshIndexChecker interface {
	HasLSHIndex(bookFileID string) bool
}

// lshBackfillCore is the body of runLSHBackfill, shared by both shells.
func lshBackfillCore(ctx context.Context, env lshBackfillEnv) (lshBackfillResult, error) {
	if env.Store == nil {
		return lshBackfillResult{}, fmt.Errorf("database store not available")
	}

	log := env.Logger
	startedAt := time.Now()

	// Optional fast-skip check: if the store exposes HasLSHIndex we skip
	// rows that already have an index entry, otherwise we re-write.
	checker, _ := database.AsCapability[lshIndexChecker](env.Store)
	hasChecker := checker != nil

	// Frame 0: loading. Real N comes once we've listed the rows.
	prog := newProgress(env.kindEnv, 0)
	prog.Start("Loading book files for LSH backfill…")

	files, err := env.Store.GetAllBookFilesCore()
	if err != nil {
		return lshBackfillResult{}, fmt.Errorf("load book files: %w", err)
	}
	total := len(files)

	prog = newProgress(env.kindEnv, total)
	prog.Start(fmt.Sprintf("Backfilling LSH index for %d book files…", total))

	if total == 0 {
		prog.Done("No book files to scan.")
		return lshBackfillResult{}, nil
	}

	// Tallies are atomics: the item loop runs fn on a worker pool, and its Label
	// closure is called from the worker goroutines too (HEAD's registry.RunItems
	// invokes Label inside each worker), so a plain int here would be a data
	// race in both places. The Label is a counter label, so only HEAD's pool
	// carries it (seams.d/F5-05.md).
	var indexed, skippedNoFP, skippedAlreadyIndexed, failed, gone atomic.Int64

	if err := env.Items(ctx, lshBackfillParallelism(), total, kindItemsOptions{
		// One row per item and the work is a DB read plus a DB write (CPU
		// for the index hook), so size the pool to the cores. Rows are
		// disjoint: each item writes only its own book_file row, held under
		// its book (booklock) from the re-read to the re-save, so two files
		// of one book queue on the book rather than run together. The
		// re-save changes no path, Duration or FileSize either way, so the
		// book aggregate UpdateBookFile recomputes comes out the same.
		Label: func(i, t int) string {
			return fmt.Sprintf("LSH backfill %d/%d (indexed=%d skip-no-fp=%d skip-existing=%d fail=%d)",
				i+1, t, indexed.Load(), skippedNoFP.Load(), skippedAlreadyIndexed.Load(), failed.Load())
		},
	}, func(ctx context.Context, i int) error {
		f := files[i]
		// A cancelled op must not start another write. The pool only checks
		// ctx while dispatching, and its dispatcher picks at random when a
		// worker slot is free AND ctx is done, so items already handed to a
		// worker (and a few dispatched after the cancel) reach this function
		// with a dead ctx. Without this guard each of them still hydrates and
		// rewrites its row. The skipped item is not a failure and is not
		// counted; the cancel is reported once, after the pool returns.
		if ctx.Err() != nil {
			return nil
		}
		// Proxy gate: AcoustIDFingerprintDurationSec > 0 means a whole-file
		// fingerprint was computed, even though BookFileCore never carries
		// the AcoustIDFingerprint bytes themselves. See the doc comment
		// above for why this is safe.
		if f.AcoustIDFingerprintDurationSec == 0 {
			skippedNoFP.Add(1)
		} else if hasChecker && checker.HasLSHIndex(f.ID) {
			skippedAlreadyIndexed.Add(1)
		} else {
			// Hydrate the full row and re-save THAT so
			// PebbleStore.writeBookFileSecondaryIndexes writes the fpidx +
			// fpidx_meta entries with the real fingerprint bytes intact. The
			// hydrate and the re-save happen under the book's lock, so the
			// re-save cannot put back a row another job changed in between.
			// A row gone by then is skipped and counted, not a failure.
			saved, serr := saveFileHeld(ctx, env.Lock, kindView{env.Store, env.Writer}, database.BookFile{ID: f.ID, BookID: f.BookID},
				func(*database.BookFile) bool { return true })
			switch {
			case serr != nil:
				log.Warn("acoustid lsh-backfill: re-save failed", "id", f.ID, "err", serr)
				failed.Add(1)
			case !saved:
				log.Info("acoustid lsh-backfill: row gone before its re-save", "id", f.ID)
				gone.Add(1)
			default:
				indexed.Add(1)
			}
		}
		return nil
	}); err != nil {
		return lshBackfillResult{}, err
	}
	// Items skipped by the per-item guard return nil, and a sequential
	// pool (one core) can finish its last item without re-checking ctx,
	// so surface the cancel here rather than report a partial run complete.
	if err := ctx.Err(); err != nil {
		return lshBackfillResult{}, err
	}

	log.Info("acoustid lsh-backfill: complete",
		"indexed", indexed.Load(),
		"skipped_no_fp", skippedNoFP.Load(),
		"skipped_already_indexed", skippedAlreadyIndexed.Load(),
		"failed", failed.Load(),
		"gone", gone.Load(),
		"elapsed", time.Since(startedAt).Round(time.Second))

	prog.Done(fmt.Sprintf("LSH backfill complete: indexed=%d skipped_no_fp=%d skipped_existing=%d failed=%d gone=%d (elapsed %s)",
		indexed.Load(), skippedNoFP.Load(), skippedAlreadyIndexed.Load(), failed.Load(), gone.Load(), time.Since(startedAt).Round(time.Second)))
	return lshBackfillResult{
		Total: total, Indexed: int(indexed.Load()), SkippedNoFingerprint: int(skippedNoFP.Load()),
		SkippedAlreadyIndexed: int(skippedAlreadyIndexed.Load()), Failed: int(failed.Load()), Gone: int(gone.Load()),
	}, nil
}
