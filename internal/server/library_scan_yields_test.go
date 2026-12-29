// file: internal/server/library_scan_yields_test.go
// guid: 4c7e1a95-2f6b-4d83-9a10-6e5b8d3c2f47

package server

import (
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/plugins/maintenance"
)

// Both library scan kinds may be quiesced by a stand-down, and they run under
// the key the applies stand down. Without Yields core keeps new scans queued
// but leaves a running scan writing beside an apply whose write set does not
// overlap it; HEAD's AcquireScanStandDown parked it.
func TestLibraryScanKinds_YieldToAStandDownOnTheirKey(t *testing.T) {
	deps := t7TestDeps(t)
	seen := map[tasks.Kind]bool{}
	for _, d := range t7KindList(&Server{}, deps, nil) {
		k := d.Kind()
		if k != "books.library.scan" && k != libraryScanFullKind {
			continue
		}
		seen[k] = true
		c := tasks.CommonOf(d)
		require.True(t, c.Yields, "%s must yield to a stand-down", k)
		require.Equal(t, tasks.ResumeContinue, c.Resume, "%s: Yields requires ResumeContinue", k)
		require.Equal(t, deps.StandDownKey, c.ConcurrencyKey, "%s runs under the key the applies stand down", k)
	}
	require.Len(t, seen, 2, "both scan kinds are built")
}

// The maintenance applies that park the whole scan stand this key down as well:
// the scan's folder batches and a folder import must run under it and yield, or
// the stand-down would hold nothing.
func TestScanBatchesKey_IsTheKeyBatchesAndImportRunUnder(t *testing.T) {
	seen := map[tasks.Kind]bool{}
	for _, d := range t7KindList(&Server{}, t7TestDeps(t), nil) {
		k := d.Kind()
		if k != scanProcessKind && k != "books.library.import" {
			continue
		}
		seen[k] = true
		c := tasks.CommonOf(d)
		require.Equal(t, maintenance.ScanBatchesKey, c.ConcurrencyKey, "%s", k)
		require.True(t, c.Yields, "%s must yield to a stand-down", k)
		require.Equal(t, tasks.ResumeContinue, c.Resume, "%s: Yields requires ResumeContinue", k)
	}
	require.Len(t, seen, 2, "both kinds are built")
}
