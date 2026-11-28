// file: internal/books/cutover/m4/viewstamp_owner_test.go
// version: 1.0.0
// guid: 3b9d6e21-f845-4c0a-9a17-2d7c5e08b4f3
// last-edited: 2026-11-28

package m4_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
)

// booksModule is the ID of the module whose Cutover func hands M4 its importer.
// The kernel scopes that importer to the ID (lateTasks.StampView refuses a kind
// whose first segment is not the module's), so every kind M4 stamps has to be
// this module's. Written as the literal the registry uses ("books", the
// namespace of every kind in kindrename's table), not read from the code under
// test.
const booksModule = "books"

// stampedKindFloor is, per R2 corpus store, the number of distinct kinds M4
// stamps today (ViewOf as headLikeViewOf: every kind but core's), observed at
// the F5-18 reach N1 commit. The cell fails below it, so a corpus that stopped
// exercising the stamping (or a step that stopped stamping) cannot pass by
// recording nothing. Raise it when the corpus grows; lowering it needs a reason.
var stampedKindFloor = map[string]int{"stage1": 14, "overlay": 16}

// TestCutover_EveryStampedKindBelongsToTheBooksModule (F5-18 reach N1): over
// each R2 corpus store, M4 stamps only kinds in the books namespace, and
// stamps at least stampedKindFloor distinct kinds (its floor). The kernel refuses a stamp
// for a kind the stamping module does not own, and a core kind (no module is
// "core"), so one stray kind here would fail the cutover step on the real boot.
// Killed by M4 stamping a kind outside "books." (the cell names it).
func TestCutover_EveryStampedKindBelongsToTheBooksModule(t *testing.T) {
	for _, corpus := range []string{"stage1", "overlay"} {
		t.Run(corpus, func(t *testing.T) {
			r := newRig(t, withCorpus(corpus))
			r.viewOf = headLikeViewOf(&viewOfCalls{})
			r.runObserve(t, func(context.Context, *snap) {})
			r.imp.mu.Lock()
			var kinds []tasks.Kind
			for k := range r.imp.stamps {
				kinds = append(kinds, k)
			}
			r.imp.mu.Unlock()
			slices.Sort(kinds)
			t.Logf("%s: %d distinct kinds stamped", corpus, len(kinds))
			if len(kinds) < stampedKindFloor[corpus] {
				t.Errorf("%d distinct kinds stamped, want at least %d", len(kinds), stampedKindFloor[corpus])
			}
			for _, k := range kinds {
				if k.Module() != booksModule || strings.HasPrefix(string(k), "core.") {
					t.Errorf("M4 stamped %q, a kind of module %q: the kernel refuses it for the books module", k, k.Module())
				}
			}
		})
	}
}
