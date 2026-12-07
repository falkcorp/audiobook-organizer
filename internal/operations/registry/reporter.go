// file: internal/operations/registry/reporter.go
// version: 1.4.0
// guid: e5f6a7b8-c9d0-1e2f-3a4b-5c6d7e8f9a0b
// last-edited: 2026-12-07

package registry

import "github.com/falkcorp/audiobook-organizer/internal/opreport"

// The reporter interfaces moved to internal/opreport at the tasks flip (F5-18
// slice 5), so the shared helpers that take one no longer import the registry.
// These aliases keep the HEAD engine and its test shells compiling until the
// registry is deleted.
type (
	Reporter        = opreport.Reporter
	LivenessToucher = opreport.LivenessToucher
	ResultSetter    = opreport.ResultSetter
)
