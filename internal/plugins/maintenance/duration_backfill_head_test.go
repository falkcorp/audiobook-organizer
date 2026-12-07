// file: internal/plugins/maintenance/duration_backfill_head_test.go
// version: 1.0.0
// guid: 817ba6bf-da61-4684-b243-d5255f90f3cc
// last-edited: 2026-12-07

// Package maintenance — op maintenance.duration-reextract.
//
// PR #1555 fixed internal/mediainfo to read the TRUE audio-stream duration via
// ffprobe instead of the old fileSize÷assumed-bitrate estimate. The old estimator
// assumed 128 kbps for m4b/m4a, so those durations were routinely ~2× too short.
// Every Book row imported before that fix still carries the wrong duration, which
// poisons dedup duration-matching (checkDurationMatch) and metadata scoring.
//
// This op re-derives the real duration and corrects durations when the new value
// differs meaningfully from the stored one (see "Source priority (v3)" below for
// where the real value comes from). It NEVER overwrites a stored value with an
// ffprobe-fallback ESTIMATE (DurationEstimated==true) and skips books with any
// unreadable segment. Dry-run by default: previews counts; set dryRun=false to
// apply.
//
// Scope (v2): handles BOTH book layouts.
//   - Multi-file books (audio across BookFiles; Book.FilePath may be a directory):
//     re-extract EVERY segment, correct each BookFile.Duration that drifted, and
//     sum the corrected segments into Book.Duration. The drifted segments of one
//     book are written in ONE UpdateBookFiles call: each row is written by ID
//     with UpdateBookFile's semantics (AcoustID fingerprint preserved, PR #1552;
//     memdb refreshed, PR #1560), and the book aggregates are recomputed ONCE
//     after the rows, not once per row. Per-row UpdateBookFile recomputed the
//     book after every segment, re-reading all of its rows each time; a
//     1,494-file book took ~25 minutes that way on 2026-09-19 and the stuck-op
//     watchdog killed the run.
//   - Virtual single-file books (no BookFile rows): probe Book.FilePath and write
//     Book.Duration directly.
// A book is corrected only when ALL present segments yield a real (non-estimated)
// duration — a single missing/unreadable/estimated segment makes the total
// untrustworthy, so the whole book is skipped (counted) rather than half-written.
// Book.Duration is what dedup's checkDurationMatch consumes.
//
// Source priority (v3): fingerprinting already measured and stored the real
// decode duration in BookFile.AcoustIDFingerprintDurationSec for ~275K files. v3
// reads that stored value FIRST and treats it as authoritative — no stat, no
// ffprobe — so the fingerprinted majority of the backlog is a fast pure-DB pass.
// ffprobe is the fallback only for never-fingerprinted segments (and virtual
// single-file books, which have no BookFile row to carry the value). The summary
// reports from-fingerprint vs from-ffprobe so a dry-run reveals the fast/slow
// split. The FingerprintFailedAt tombstone does NOT gate the ffprobe fallback:
// ffprobe can still read a container header even when full-decode fingerprinting
// failed, and the worst case is simply skipping the book.
//
// Parallelism (v4): the Workers param controls how many books are processed
// concurrently (default 4, max 16). The fp-fast path is pure-DB and near-instant;
// the ffprobe path shells out per file and is the real bottleneck. Parallelising
// over books means up to Workers ffprobe subprocesses run at once, cutting wall
// clock for the ffprobe tail proportionally. All DB writes happen on a single
// collector goroutine — no locking required on counters or PebbleDB writes.
// The pool itself is a seam (durationBackfillEnv.Pool): HEAD's shell runs the
// goroutines, the native shell runs the books as the items of a tasks loop
// declared Fixed(Workers); the collector is the same single goroutine in both.
//
// Liveness and cancellation: the collector reports progress at most every ~15s
// between books, and INSIDE a book's segment writes it stamps the watchdog's
// liveness clock after every row (registry.TouchLiveness) and reports a
// "segment i/n" progress line on the same ~15s cadence, so one very large book
// is not mistaken for a stuck op. ctx is checked before every book and between
// segment writes; on cancellation the op stops (each row already written is a
// complete write and its book's aggregates are recomputed) and returns
// ctx.Err(). Workers select on ctx for their result send, so a collector that
// stops early does not leave them blocked forever.
//
// Idempotent: a re-run finds already-corrected rows within tolerance and skips
// them.
//
// Row grain (mode "unknownRows", duration_backfill_unknown_rows.go): every mode
// above works per BOOK and so misses the rows nobody measured in a book the
// modes skip (copies, books ABS does not list). unknownRows walks the book_file
// rows themselves: a DB-only pass (sibling borrow, fingerprint promotion), then
// a concurrent ffprobe pass over what is left.

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) durationBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		// The one duration op. It absorbed maintenance.duration-backfill and
		// maintenance.purge-millisecond-durations on 2026-09-21: those two were
		// the SAME millisecond-divide check written twice, neither of them ever
		// filled in a missing duration, and the name "duration-backfill" on an
		// op that only rescaled existing values is what made the library look
		// like it had a working duration backfill when it did not.
		//
		// acoustid.fingerprint-duration-repair is deliberately NOT folded in: it
		// re-runs fpcalc (a full audio DECODE) to repopulate
		// BookFile.AcoustIDFingerprintDurationSec — a different field, a
		// different cost class, and Macs-only under the no-decode-on-the-server
		// rule. It is this op's UPSTREAM: the field it fills is the first source
		// of truth the segment loop below consults.
		ID:          durationBackfillOpID,
		Preview:     sdk.PreviewSpec{Params: durationReextractParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Backfill book durations",
		Description: "The single duration operation. Reads the real per-file duration already stored from fingerprinting (AcoustIDFingerprintDurationSec) first — a fast DB pass — " +
			"and falls back to ffprobe only for never-fingerprinted files. Handles both multi-file and virtual single-file books. " +
			"Corrects Book.Duration where the old fileSize÷bitrate estimate was wrong (PR #1555; m4b/m4a were ~2× too short). " +
			"Never overwrites a real duration with an estimate, and skips books with any unreadable segment. " +
			"Default dry-run previews counts (incl. fingerprint vs ffprobe split); set dryRun=false to apply. " +
			"Workers param (default 4) controls ffprobe concurrency — higher = faster ffprobe tail. " +
			"Set onlyMissingDuration=true to scope the run to books with no known duration. " +
			"mode=unknownRows is the row-grain pass: it walks book_file rows in ANY book (copies and books/itunes rows included, read-only on disk) that no one has measured, " +
			"borrows a duration from a sibling row at the same path, promotes the fingerprint duration, then ffprobes the rest (absent files are not probed; rows excluded from scanning are skipped); narrow it with fileIds / bookIds. On demand only.",
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  durationBackfillOpID,
		// Declared write-set (dispatcher Gate 3b). This op rewrites book_file
		// rows but never declared it, so nothing stopped it running beside
		// maintenance.dedupe-book-file-rows — which deletes book_file rows and
		// documents that it must never share the resource with another writer.
		Writes:       []sdk.Resource{sdk.ResBookFiles},
		Cancellable:  true,
		Isolate:      false,
		Timeout:      120 * time.Minute,
		Schedule:     nil,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:          p.runDurationBackfill,
	}
}

// durationPoolHEAD is HEAD's pool: workers goroutines each draining jobs, moved
// out of the core unchanged. It reports no progress of its own and never fails.
func durationPoolHEAD(ctx context.Context, workers, _ int, jobs <-chan database.Book, process func(context.Context, database.Book) bool) error {
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for book := range jobs {
				if !process(ctx, book) {
					return
				}
			}
		})
	}
	wg.Wait()
	return nil
}

// runDurationBackfill is the v2 shell around runDurationBackfillCore (rule R2 item 2).
func (p *Plugin) runDurationBackfill(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	params := durationReextractParams{Workers: 4, SkipAgeDays: 90} // safe defaults
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	// Absent means TRUE. This op WRITES book and segment durations, so the
	// default has to be the previewing one. Both spellings sent and
	// disagreeing is an error, never a guess: picking one would silently write
	// in a run the caller may have meant as a preview.
	dryRun, err := opmode.ResolveDryRun(durationBackfillOpID, params.DryRunSnake, params.DryRun)
	if err != nil {
		return err
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	_, err = p.runDurationBackfillCore(ctx, params, raw, durationBackfillEnv{
		t6g4Base:             t6g4HeadBase(reporter, !dryRun, headT6G4Store{OpsStore: store, deps: p.deps}, headT6G4Writer{store: store}),
		SetUnknownRowsResult: func(res UnknownRowsResult) error { return registry.ReporterSetResult(reporter, res) },
		Pool:                 durationPoolHEAD,
	})
	return err
}
