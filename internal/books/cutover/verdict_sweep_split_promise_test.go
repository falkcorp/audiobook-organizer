// file: internal/books/cutover/verdict_sweep_split_promise_test.go
// version: 1.0.0
// guid: ef807652-e181-4c7e-80fd-c39f696aaddc
// last-edited: 2026-11-28

package cutover_test

import "testing"

// verdictRowsBeforeSweepSplit is len(verdictRows) when the fixture tier last fit:
// TestRegisteredHarness_EveryVerdictIsR0sOrNamed is one top-level test, so the
// planner's hash slicing cannot divide it, and its auth-on sweep alone was most of
// the heaviest cutover slice (CUTOVER-FIXTURE-TIME, todo.d). The sweep is to be
// partitioned by principal before the table grows.
const verdictRowsBeforeSweepSplit = 44

// TestVerdictRows_SweepIsSplitBeforeTheTableGrows is an ordering promise, not a
// property of the flip: it fails when verdictRows grows past the count above while
// the sweep is still one top-level test. The partition (CUTOVER-FIXTURE-TIME)
// deletes this test with it; a row added before then is a cue to land the
// partition first, never to raise the count.
func TestVerdictRows_SweepIsSplitBeforeTheTableGrows(t *testing.T) {
	if n := len(verdictRows); n > verdictRowsBeforeSweepSplit {
		t.Fatalf("verdictRows has %d rows, more than the %d it had while TestRegisteredHarness_EveryVerdictIsR0sOrNamed "+
			"is one top-level test: partition its sweep by principal first (CUTOVER-FIXTURE-TIME), then delete this test",
			n, verdictRowsBeforeSweepSplit)
	}
}
