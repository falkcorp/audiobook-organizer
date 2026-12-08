// file: internal/plugins/dedup/enqueues_cell_test.go
// version: 0.1.0
// guid: 2b6f8d14-93a7-4e05-8c1d-5a7e30b9f2c6
// last-edited: 2026-11-28

package dedup

import (
	"testing"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/taskkit/enqtest"
)

// TestEnqueues_DedupParentsDeclareWhatTheirBodiesEnqueue runs the three dedup
// parents (the kinds that rc.Enqueue) under the kit cell's recording host: what
// a body enqueues is declared in Enqueues, and the cell sees each body enqueue
// every kind its definition declares (nothing is left Unseen, so no hand pin is
// kept for a dedup parent). The deps are newChainSpy's: lsh-index-build's enqueue
// is made after its writer calls, which the spy supplies.
func TestEnqueues_DedupParentsDeclareWhatTheirBodiesEnqueue(t *testing.T) {
	setEmbeddings(t, true)
	_, d := newChainSpy()
	p := &Plugin{}
	rep := enqtest.Check(t, p.runAllNative(d, nil), p.labelRefinementNative(d, nil), p.lshIndexBuildNative(d, nil))
	for _, k := range []tasks.Kind{lshIndexBuildKind, runAllKind, labelRefinementKind} {
		if got := rep.Enqueued[k]; len(got) == 0 {
			t.Errorf("%s: the recording host saw no enqueue, so the cell proved nothing about it (ended: %v)", k, rep.Ended[k])
		}
	}
	enqtest.AssertUnseen(t, rep, map[tasks.Kind][]tasks.Kind{})
}
