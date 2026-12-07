// file: internal/books/schedule_parity_nostarter_test.go
// version: 0.1.0
// guid: 1f9c3e60-7d24-4b85-a0c9-5e2b8d4f7a13
// last-edited: 2026-11-28

//go:build !schedparity

package books

import (
	"github.com/falkcorp/mediacore/tasks"
)

// parityStarter is nil without the schedparity tag: the schedule parity run
// needs the kernel's schedule stager, which only that build carries, so runParity
// skips and `make test-schedparity` is the run that executes it.
var parityStarter func(x tasks.Executor) (tasks.Stager, error)
