// file: internal/plugins/maintenance/enqueues_cell_test.go
// version: 0.1.0
// guid: 9a4c7e21-6d08-4b53-b2f1-3c8e05d7a469
// last-edited: 2026-11-28

package maintenance

import (
	"testing"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/taskkit/enqtest"
)

// TestEnqueues_MaintenanceParentsDeclareWhatTheirBodiesEnqueue runs the four
// maintenance parents (the kinds that rc.Enqueue) under the kit cell's recording
// host: what a body enqueues is declared in Enqueues.
//
// The cell is nearly blind here, and the test says so rather than passing on
// it. Each maintenance body enqueues from what its store holds or from a host
// the cell does not supply: the three batch parents hand books to a per-batch
// child only when the store lists books to sweep (or, for transcribe-file-intros,
// supports per-file intro writes), and library-optimize waits on each child and
// yields at the host's first deadline check, so only its first child is seen.
// The declarations the cell therefore did not verify are named below, each with
// the hand pin that covers it:
//
//   - library-optimize: TestT6G6Optimize_DeclaresEveryChildItStarts (runs the body
//     on the optimize host with both gates open and compares the started set);
//   - extract-wav-clips, transcribe-file-intros, intro-migrate-single-file:
//     TestBatchParents_DeclareTheirChild (the declared set is the one child) with
//     the sweep tests that show each parent starts that child.
func TestEnqueues_MaintenanceParentsDeclareWhatTheirBodiesEnqueue(t *testing.T) {
	t6g6OptimizeFlags(t, true, true)
	defs := batchDefs(t)
	optimize := t6g6ByKind(t, (&Plugin{}).t6g6Kinds(newT6G6Probe(t).deps(), nil), optimizeKind)
	rep := enqtest.Check(t, optimize, defs[extractWAVClipsKind], defs[fileIntroKind], defs[introMigrateSingleFileKind])
	enqtest.AssertUnseen(t, rep, map[tasks.Kind][]tasks.Kind{
		optimizeKind: {
			t6g6KindFor(optimizeChildFingerprintRescan), t6g6KindFor(optimizeChildAcoustIDScan), t6g6KindFor(optimizeChildAcoustIDBackfill),
		},
		extractWAVClipsKind:        {extractWAVBatchChildKind},
		fileIntroKind:              {fileIntroBatchChildKind},
		introMigrateSingleFileKind: {introMigrateBatchChildKind},
	})
}
