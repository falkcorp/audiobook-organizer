// file: internal/server/metadata_scan_standdown_head_test.go
// guid: 703f2da7-f59f-464b-bb66-f08a17829b93

package server

import (
	"context"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

// scanGate resolves the blocking scan stand-down gate at call time. Tests set
// scanStandDownGateOverride; production uses the *Server methods, which
// delegate to s.opRegistry and are no-ops when it is nil.
//
// Only ops use it. Request handlers took a no-wait variant that answered 409
// while any scan ran; since 2026-09-30 they coordinate per book instead
// (internal/scanlock) and never refuse because a scan is running.
func (s *Server) scanGate() opsregistry.ScanStandDownGate {
	if s.scanStandDownGateOverride != nil {
		return s.scanStandDownGateOverride
	}
	return s
}

// holdMetadataScanStandDown is the op-side acquire for every metadata-applying
// op registered in package server. See headops.HoldScanStandDown.
func (s *Server) holdMetadataScanStandDown(ctx context.Context, reporter opsregistry.Reporter, reason string) (*headops.ScanStandDownHold, error) {
	return headops.HoldScanStandDown(ctx, s.scanGate(), reporter, reason)
}
