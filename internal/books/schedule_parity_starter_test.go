// file: internal/books/schedule_parity_starter_test.go
// version: 0.1.0
// guid: 8b1d5f93-2a70-4c4e-9e36-d1f7a05c8b24
// last-edited: 2026-11-28

//go:build schedparity

package books

import "github.com/falkcorp/mediacore/kernel"

// parityStarter is the stager core's scheduler starts through in the parity
// run: the kernel's own, from the schedparity build (core/kernel/
// schedparity_starter.go).
var parityStarter = kernel.ScheduleParityStarter
