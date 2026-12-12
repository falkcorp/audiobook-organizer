// file: internal/books/swap_slot_test.go
// version: 1.0.1
// guid: 7c3e1a95-4b8d-4f26-9e07-d2a6b58f1c43
// last-edited: 2026-12-12

package books

import (
	"os"
	"path/filepath"

	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// TestSwapSlotExclusive's ABO half runs through core backup since the flip
// (F8-04a): TestCoreRestoreStager_SwapSlotExclusive.

// stagingLeft lists the restore staging directories beside h's store.
func (h *offlineABO) stagingLeft() []string {
	h.t.Helper()
	entries, _ := os.ReadDir(filepath.Join(filepath.Dir(h.path), restorejournal.AsideDirName))
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}
