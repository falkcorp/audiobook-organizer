// file: internal/maintenance/jobs/backfill_file_hashes_yield_test.go
// guid: 6a4d1e93-0b7c-4f25-8e38-9d2b5c7a1f40

package jobs_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/jobs"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// hbNormalized is a report with the library root replaced, so two runs over two
// temp libraries compare equal when they did the same thing.
func hbNormalized(rows []hbReportRow, root string) []hbReportRow {
	out := make([]hbReportRow, len(rows))
	for i, r := range rows {
		r.path = strings.ReplaceAll(r.path, root, "<root>")
		r.reason = strings.ReplaceAll(r.reason, root, "<root>")
		out[i] = r
	}
	return out
}

// hbWantCounts is what an uninterrupted run over hbMixedLibrary(n) reports.
func hbWantCounts(n int) hbCounts {
	want := hbCounts{}
	for i := range n {
		switch {
		case i%10 == 0:
			want["hashed"]++
		case i%7 == 0:
			want["skipped_no_path"]++
		default:
			want["not_found"]++
		}
	}
	return want
}

// The hashing pool is an optimisation, not a behaviour: one worker and eight
// produce the same counts, the same report IN THE SAME ORDER, the same stored
// hashes (each written once) and the same per-book recomputes, in apply and in
// dry run, across three chunks. Run under -race this is also what exercises the
// pool's shared state (the report's done set, the reporter, the not-found log
// counter) with real contention.
func TestBackfillFileHashes_WorkerCountDoesNotChangeTheResult(t *testing.T) {
	const total = 1300 // chunks: [0,512) [512,1024) [1024,1300)
	type result struct {
		counts     hbCounts
		rows       []hbReportRow
		hashes     map[string]string
		writes     map[string]int
		recomputes map[string]int
	}
	run := func(t *testing.T, workers string, dryRun bool) result {
		t.Setenv("ABK_HASH_BACKFILL_WORKERS", workers)
		root := hbLibrary(t)
		h := newHBStore(t, hbMixedLibrary(t, root, total)...)
		_, c, report := runHB(t, h.store(), hbRun{opID: "01WORKERS" + workers, dryRun: dryRun})
		rows := hbNormalized(hbReadReport(t, report), root)
		h.mu.Lock()
		defer h.mu.Unlock()
		hashes := map[string]string{}
		maps.Copy(hashes, h.hashCalls)
		writes := map[string]int{}
		maps.Copy(writes, h.writes)
		recomputes := map[string]int{}
		maps.Copy(recomputes, h.recomputes)
		return result{counts: c, rows: rows, hashes: hashes, writes: writes, recomputes: recomputes}
	}
	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("dry_run=%v", dryRun), func(t *testing.T) {
			seq := run(t, "1", dryRun)
			par := run(t, "8", dryRun)

			assert.Equal(t, hbWantCounts(total), seq.counts, "the sequential baseline is the shape of the rows")
			assert.Equal(t, seq.counts, par.counts)
			assert.Equal(t, seq.rows, par.rows, "same report, same order")
			assert.Len(t, par.rows, total)
			assert.Equal(t, seq.hashes, par.hashes)
			assert.Equal(t, seq.writes, par.writes)
			assert.Equal(t, seq.recomputes, par.recomputes)
			if dryRun {
				assert.Empty(t, par.hashes, "a dry run stores nothing")
			} else {
				assert.Len(t, par.hashes, hbWantCounts(total)["hashed"])
				for id, n := range par.writes {
					assert.Equal(t, 1, n, "hash for %s stored %d times", id, n)
				}
			}
		})
	}
}

// yieldCtx is a run context with the operation ID and a deadline `in` from now.
func yieldCtx(t *testing.T, opID string, in time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(maintenance.WithOperationID(context.Background(), opID), in)
	t.Cleanup(cancel)
	return ctx
}

func hbRunCtx(t *testing.T, ctx context.Context, store maintenance.JobStore, dryRun bool) (*noopReporter, error) {
	t.Helper()
	j, err := maintenance.Get("backfill-file-hashes")
	require.NoError(t, err)
	rep := &noopReporter{}
	if h, ok := hbCheckpoints.Load(store); ok {
		if id := maintenance.OperationIDFromCtx(ctx); id != "" {
			ctx = operations.WithCheckpoints(ctx, hbCP{h: h.(*hbStore), id: id})
		}
	}
	return rep, j.Run(ctx, store, rep, dryRun)
}

// A run that is near its deadline stops BETWEEN chunks, restarts under the same
// operation id as often as it takes, and ends with exactly the report and stored
// hashes an uninterrupted run has: each attempt's report is a whole number of
// chunks and a contiguous prefix of the rows, no row is skipped or counted twice,
// each hash is stored once. Run in apply and in dry run (where the report is the
// only progress record).
func TestBackfillFileHashes_YieldsBeforeTheDeadlineAndResumesExactly(t *testing.T) {
	const total = 1300 // chunks: [0,512) [512,1024) [1024,1300)
	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("dry_run=%v", dryRun), func(t *testing.T) {
			// The margin exceeds the whole deadline, so every attempt that has made
			// progress yields at its first chunk boundary.
			defer jobs.SetHashBackfillYieldMargin(time.Hour)()
			root := hbLibrary(t)
			h := newHBStore(t, hbMixedLibrary(t, root, total)...)
			const opID = "01YIELDRESUME"
			reportFile := filepath.Join(root, ".reports", "backfill-file-hashes-"+opID+".tsv")

			var onDisk []int // report rows after each attempt
			var lastRep *noopReporter
			attempts := 0
			for {
				attempts++
				require.LessOrEqual(t, attempts, 5, "the run must finish: a yield without progress would loop")
				rep, err := hbRunCtx(t, yieldCtx(t, opID, 30*time.Minute), h.store(), dryRun)
				lastRep = rep
				if err == nil {
					break
				}
				require.ErrorIs(t, err, maintenance.ErrContinueInPlace)
				require.ErrorIs(t, err, opsregistry.ErrContinueInPlace, "the job's sentinel IS the registry's")
				rows := hbReadReport(t, reportFile)
				onDisk = append(onDisk, len(rows))
				assert.Zero(t, len(rows)%jobs.HashBackfillChunkSize, "a pause leaves whole chunks on disk")
				for i, r := range rows { // a contiguous prefix: nothing unfinished was claimed, nothing skipped
					require.Equal(t, fmt.Sprintf("f%04d", i), r.fileID, "report row %d", i)
				}
				assert.NotNil(t, h.state[opID], "the started marker survives a pause: this operation is not finished")
				for _, l := range rep.logs {
					assert.NotContains(t, l, "hashed=", "a paused attempt must not write the run's summary")
				}
			}

			assert.Equal(t, 3, attempts, "three chunks, one per attempt")
			assert.Equal(t, []int{512, 1024}, onDisk)
			c, report := hbSummary(t, lastRep)
			assert.Equal(t, hbWantCounts(total), c, "the last attempt's summary counts the whole operation")
			assert.NotContains(t, lastRep.logs[len(lastRep.logs)-1], "counts cover only")
			rows := hbReadReport(t, report)
			assert.Len(t, rows, total)
			assert.Len(t, hbDistinctIDs(t, rows), total)
			for i, r := range rows {
				require.Equal(t, fmt.Sprintf("f%04d", i), r.fileID, "report row %d", i)
			}
			if dryRun {
				assert.Empty(t, h.hashed())
			} else {
				assert.Len(t, h.hashed(), hbWantCounts(total)["hashed"])
				for id, n := range h.writes {
					assert.Equal(t, 1, n, "hash for %s stored %d times", id, n)
				}
			}
		})
	}
}

// An attempt that has made no progress does not yield, however close the
// deadline: a restart that did nothing would be restarted forever. Here the first
// chunk is already hashed (nothing to count), so the pause comes after the second.
func TestBackfillFileHashes_NoYieldWithoutProgress(t *testing.T) {
	defer jobs.SetHashBackfillYieldMargin(time.Hour)()
	root := hbLibrary(t)
	files := hbMixedLibrary(t, root, 1300)
	for i := range files[:jobs.HashBackfillChunkSize] {
		files[i].FileHash = "have" // chunk 1: every row already hashed, so nothing is counted
	}
	h := newHBStore(t, files...)
	const opID = "01YIELDNOPROGRESS"

	_, err := hbRunCtx(t, yieldCtx(t, opID, 30*time.Minute), h.store(), true)

	require.ErrorIs(t, err, maintenance.ErrContinueInPlace)
	rows := hbReadReport(t, filepath.Join(root, ".reports", "backfill-file-hashes-"+opID+".tsv"))
	require.Len(t, rows, jobs.HashBackfillChunkSize, "chunk 1 counted nothing and did not pause; chunk 2 did the work and paused")
	assert.Equal(t, fmt.Sprintf("f%04d", jobs.HashBackfillChunkSize), rows[0].fileID)
}

// A run that has no deadline, or no operation id to continue under, or is on its
// last chunk, never yields: it just runs.
func TestBackfillFileHashes_NoYieldWhenItCannotContinue(t *testing.T) {
	defer jobs.SetHashBackfillYieldMargin(time.Hour)()
	for _, tc := range []struct {
		name string
		ctx  func(t *testing.T) context.Context
		rows int
	}{
		{"no deadline", func(*testing.T) context.Context {
			return maintenance.WithOperationID(context.Background(), "01YIELDNODEADLINE")
		}, 1300},
		{"no operation id", func(t *testing.T) context.Context {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
			t.Cleanup(cancel)
			return ctx
		}, 1300},
		{"last chunk", func(t *testing.T) context.Context { return yieldCtx(t, "01YIELDLAST", 30*time.Minute) }, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := hbLibrary(t)
			h := newHBStore(t, hbMixedLibrary(t, root, tc.rows)...)

			rep, err := hbRunCtx(t, tc.ctx(t), h.store(), true)

			require.NoError(t, err)
			c, _ := hbSummary(t, rep)
			assert.Equal(t, hbWantCounts(tc.rows), c)
		})
	}
}

// The margin grows with the slowest chunk: a chunk that takes a while must still
// finish inside the deadline, so the pause comes earlier the slower chunks are.
//
// Time is a fake clock the job reads through hbNow, and the context's real
// deadline is 30 minutes away, so no real duration decides anything and a loaded
// agent cannot make the deadline arrive before the yield decision. The fake clock
// starts 400ms before the deadline and each chunk's commit advances it by the
// chunk's duration. With a margin floor of 1ms:
//
//   - a 150ms chunk leaves 250ms, under twice the chunk (300ms): the run pauses
//     after the first chunk, though the floor alone would have let it go on;
//   - a 10ms chunk leaves 390ms then 380ms, over twice the chunk (20ms): the run
//     takes every chunk and finishes.
func TestBackfillFileHashes_YieldMarginScalesWithTheSlowestChunk(t *testing.T) {
	for _, tc := range []struct {
		name      string
		chunk     time.Duration
		wantYield bool
		wantRows  int
	}{
		{"slow chunk pauses early", 150 * time.Millisecond, true, jobs.HashBackfillChunkSize},
		{"fast chunks do not", 10 * time.Millisecond, false, 1300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer jobs.SetHashBackfillYieldMargin(time.Millisecond)()
			const opID = "01YIELDSCALES"
			ctx := yieldCtx(t, opID, 30*time.Minute)
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			var mu sync.Mutex
			now := deadline.Add(-400 * time.Millisecond)
			defer jobs.SetHashBackfillClock(func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			})()
			defer jobs.SetHashBackfillCommitHook(func(stage string, _ int) error {
				if stage == "after-commit" {
					mu.Lock()
					now = now.Add(tc.chunk)
					mu.Unlock()
				}
				return nil
			})()
			root := hbLibrary(t)
			h := newHBStore(t, hbMixedLibrary(t, root, 1300)...)

			_, err := hbRunCtx(t, ctx, h.store(), true)

			rows := hbReadReport(t, filepath.Join(root, ".reports", "backfill-file-hashes-"+opID+".tsv"))
			assert.Len(t, rows, tc.wantRows)
			if !tc.wantYield {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, maintenance.ErrContinueInPlace, "a run that waited for the deadline would have been cancelled mid-chunk")
			assert.False(t, errors.Is(err, context.DeadlineExceeded))
		})
	}
}

// The registry only honours a yield for a def that resumes in place, so the job
// must declare it.
func TestBackfillFileHashes_PolicyResumesInPlace(t *testing.T) {
	j, err := maintenance.Get("backfill-file-hashes")
	require.NoError(t, err)
	assert.Equal(t, opsregistry.ResumeRestart, j.Policy().ResumePolicy)
	assert.Equal(t, opsregistry.LivenessManual, j.Policy().Liveness, "the watchdog still kills a run that stops reporting")
	assert.Equal(t, 4*time.Hour, j.Policy().Timeout, "the per-attempt cap that kills a stuck run is unchanged")
}

// seedingReporter is a maintenance.ProgressReporter that, like the real one,
// can be seeded, and keeps the position the job reports.
type seedingReporter struct {
	noopReporter
	cur       int
	positions []int // every position reported, in order
	seeded    int   // the last seed, -1 if never seeded
}

func (r *seedingReporter) Increment() { r.cur++; r.positions = append(r.positions, r.cur) }
func (r *seedingReporter) SeedProgress(done int) {
	r.cur, r.seeded = done, done
	r.positions = append(r.positions, done)
}

// A resumed attempt reports the position the earlier one stopped at (the whole
// chunks the report already accounts for) and continues from it, so the progress
// bar does not fall back to the start at a pause and the registry, which counts
// ops.items from the position the row held, does not count the finished rows a
// second time. Across the attempts the reported positions climb to the total and
// never go back.
func TestBackfillFileHashes_ResumedAttemptContinuesTheReportedPosition(t *testing.T) {
	const total = 1300 // chunks: [0,512) [512,1024) [1024,1300)
	defer jobs.SetHashBackfillYieldMargin(time.Hour)()
	root := hbLibrary(t)
	h := newHBStore(t, hbMixedLibrary(t, root, total)...)
	const opID = "01YIELDSEED"
	j, err := maintenance.Get("backfill-file-hashes")
	require.NoError(t, err)

	var reps []*seedingReporter
	for attempt := 1; ; attempt++ {
		require.LessOrEqual(t, attempt, 5, "the run must finish")
		rep := &seedingReporter{seeded: -1}
		reps = append(reps, rep)
		if err := j.Run(yieldCtx(t, opID, 30*time.Minute), h.store(), rep, true); err == nil {
			break
		} else {
			require.ErrorIs(t, err, maintenance.ErrContinueInPlace)
		}
	}
	require.Len(t, reps, 3)

	assert.Equal(t, -1, reps[0].seeded, "a first attempt has nothing finished to skip")
	assert.Equal(t, 512, reps[1].seeded, "the second attempt starts where the first stopped")
	assert.Equal(t, 1024, reps[2].seeded, "the third attempt starts where the second stopped")
	last := 0
	for i, rep := range reps {
		require.NotEmpty(t, rep.positions)
		assert.GreaterOrEqual(t, rep.positions[0], last, "attempt %d starts at or after where the last one stopped: the bar must not drop", i+1)
		for k := 1; k < len(rep.positions); k++ {
			require.Equal(t, rep.positions[k-1]+1, rep.positions[k], "attempt %d position steps by one row", i+1)
		}
		last = rep.positions[len(rep.positions)-1]
	}
	assert.Equal(t, total, last, "the operation ends at its total")
	// Rows are counted once across the attempts: each attempt reports only the
	// rows it walked, the seeded ones not again.
	walked := 0
	for _, rep := range reps {
		walked += len(rep.positions)
		if rep.seeded >= 0 {
			walked-- // the seed itself is a position, not a walked row
		}
	}
	assert.Equal(t, total, walked, "every row walked exactly once across the attempts")
}
