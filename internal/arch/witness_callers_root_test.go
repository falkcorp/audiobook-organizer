// file: internal/arch/witness_callers_root_test.go
// version: 0.1.0
// guid: 2e6a9c14-7b30-4d85-9f1c-a3d8b5e07c26
// last-edited: 2026-11-29

package arch

import (
	"testing"

	"github.com/falkcorp/mediacore/archtest"
)

// TestWitnessCallersRoot is core's witness fence run over the root module: no
// package here may build a witness key or read a witness from a store. Core's
// own run of the fence (archtest.WitnessCallers) loads only core, so a root
// package that called them was undetected before this.
func TestWitnessCallersRoot(t *testing.T) {
	archtest.WitnessCallersRoot(t)
}
