// file: internal/maintenance/jobs/backfill_file_hashes_export_test.go
// guid: 7b3e9d15-4c2a-4f68-a0d1-e5b8c2f4a913

package jobs

import "time"

// HashBackfillChunkSize lets the external tests aim a cancellation at a
// position inside a chunk without copying the number.
const HashBackfillChunkSize = hashBackfillChunkSize

// SetHashBackfillCommitHook installs a hook that is called inside each chunk
// commit (stages "after-journal", "after-store", "after-flush") and returns a
// function that removes it. A non-nil error from the hook stops the commit at
// that point, leaving what a process kill there would leave.
func SetHashBackfillCommitHook(f func(stage string, chunkStart int) error) (restore func()) {
	prev := hbCommitHook
	hbCommitHook = f
	return func() { hbCommitHook = prev }
}

// SetHashBackfillYieldMargin sets the least time left before the run's deadline
// at which the job pauses for a restart, and returns a function that restores it.
func SetHashBackfillYieldMargin(d time.Duration) (restore func()) {
	prev := hbYieldMargin
	hbYieldMargin = d
	return func() { hbYieldMargin = prev }
}

// SetHashBackfillClock replaces the clock the job's yield decision reads (chunk
// start, chunk duration, time left to the deadline) and the stop time is judged on, and
// returns a function that restores it. A run with a stop_at calls the clock from
// its workers too, so it must be safe for concurrent use.
func SetHashBackfillClock(now func() time.Time) (restore func()) {
	prev := hbNow
	hbNow = now
	return func() { hbNow = prev }
}
