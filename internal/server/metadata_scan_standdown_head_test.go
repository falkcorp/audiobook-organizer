// file: internal/server/metadata_scan_standdown_head_test.go
// guid: 703f2da7-f59f-464b-bb66-f08a17829b93

package server

import (
	"context"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

// scanGates holds the scan stand-down gate a test gave a server's run shells.
// The native kinds take the kernel's own hold (t7NativeStandDown).
var scanGates sync.Map // *Server -> headops.ScanStandDownGate

// gateScans makes s's run shells take gate.
func gateScans(s *Server, gate headops.ScanStandDownGate) *Server {
	scanGates.Store(s, gate)
	return s
}

// scanGate is the gate gateScans gave s, or one that always grants.
func (s *Server) scanGate() headops.ScanStandDownGate {
	if g, ok := scanGates.Load(s); ok {
		return g.(headops.ScanStandDownGate)
	}
	return openScanGate{}
}

type openScanGate struct{}

func (openScanGate) AcquireScanStandDown(context.Context, string, string) (func(), error) {
	return func() {}, nil
}
func (openScanGate) RenewScanStandDown(string) bool { return true }

// holdMetadataScanStandDown is the op-side acquire for every metadata-applying
// op registered in package server. See headops.HoldScanStandDown.
func (s *Server) holdMetadataScanStandDown(ctx context.Context, reporter taskkit.Reporter, reason string) (*headops.ScanStandDownHold, error) {
	return headops.HoldScanStandDown(ctx, s.scanGate(), reporter, reason)
}
