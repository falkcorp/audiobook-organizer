// file: core/archtest/guards/testdata/outboxcalls/fail/fail.go
// version: 1.0.0
// guid: c7a2e9b4-1d58-4630-8f4b-6e0d3a9c5b17
// last-edited: 2026-11-28

// Package fail starts a run from an outbox handler the way a ConsumeIntoTask
// consumer's own startRun does, from outside it.
package fail

import (
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/outbox"
	"github.com/falkcorp/mediacore/tasks"
)

// consume is a ConsumeTx-style handler that names a kind no consumer declared.
func consume(tx *outbox.Tx) error {
	_, err := tx.StartRun("batman.undeclared", tasks.StartRequest{Mode: tasks.ModeRequestLive})
	return err
}

// viaValue calls the same method through a method value.
func viaValue(tx *outbox.Tx) error {
	start := tx.StartRun
	_, err := start("batman.undeclared", tasks.StartRequest{Mode: tasks.ModeRequestLive})
	return err
}

// widen chooses its own outbox target set.
func widen(x tasks.Executor) error {
	return executor.BindOutboxTargets(x, []tasks.Kind{"batman.undeclared"})
}
