// file: internal/books/store/pebble_store_boot_progress_test.go
// guid: 0b5e2c9d-3a64-4f3b-9d7e-5c1a8f6e2d40

package store

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/falkcorp/mediacore/startprogress"
)

// TestRunBootRepairsReportsEachRepairAsAUnit: the boot repairs raise a unit
// before each of their steps, so under startprogress.Run each repair is
// preceded by a request for start time, and a store with nothing to repair
// still reports the step.
func TestRunBootRepairsReportsEachRepairAsAUnit(t *testing.T) {
	p := newOpChangeTestStore(t)
	var n atomic.Int64
	ctx := startprogress.With(context.Background(), func() { n.Add(1) })
	if err := p.RunBootRepairs(ctx); err != nil {
		t.Fatal(err)
	}
	if n.Load() < 1 {
		t.Fatal("RunBootRepairs reported no unit, want at least the open repairs")
	}
}

// TestScanJournalTopAsksForStartTimePerUnit: the open-time journal scan reads
// every journal row, so a long journal is a long step; it calls the store's
// boot extender once per journalScanLogEvery rows it reads (05-health
// §5H.3.4), and a store with no extender (every command but serve) reads
// the same rows without one.
func TestScanJournalTopAsksForStartTimePerUnit(t *testing.T) {
	old := journalScanLogEvery
	journalScanLogEvery = 10
	t.Cleanup(func() { journalScanLogEvery = old })
	p := newOpChangeTestStore(t)
	for i := range 35 {
		if err := p.SetRaw(fmt.Sprintf("%s%04d", opChangeKeyPrefix, i), []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	var asks []string
	p.bootExtend = func(step string) { asks = append(asks, step) }
	_, rows, err := p.scanJournalTop()
	if err != nil || rows != 35 {
		t.Fatalf("scanned %d rows, err %v; want 35", rows, err)
	}
	if len(asks) != 3 {
		t.Fatalf("35 rows at 10 per unit asked %d times, want 3: %q", len(asks), asks)
	}
	p.bootExtend = nil
	if _, rows, err = p.scanJournalTop(); err != nil || rows != 35 {
		t.Fatalf("without an extender: %d rows, err %v", rows, err)
	}
}
