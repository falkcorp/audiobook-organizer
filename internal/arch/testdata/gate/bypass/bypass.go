// file: internal/arch/testdata/gate/bypass/bypass.go
// version: 1.0.0
// guid: 5c0e7a18-3d94-4b6f-a1c2-8e4f90b7d263
// last-edited: 2026-11-28

// Package bypass is the fixture of internal/arch/gate_sites_test.go: each bypassN
// function is a way to hold a start of a task kind behind a timer by hand (the
// second hand-rolled gate that core's Debounce.Requires replaces), and each pass
// function is something the guard must leave alone. It is type-checked against
// the real tasks package and never run.
package bypass

import (
	"context"
	"fmt"
	"time"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

var (
	ctx = context.Background()
	req = tasks.StartRequest{}
	rc  *tasks.RC
)

const kind = tasks.Kind("gotham.clues")

// bypass1AfterFuncLit: a start inside the literal handed to time.AfterFunc.
func bypass1AfterFuncLit(c tasks.Client, d time.Duration) {
	time.AfterFunc(d, func() { _, _ = c.Start(ctx, kind, req) })
}

// bypass2MethodValue: the method value is taken outside the literal and called
// inside it, so the selection itself is not inside the literal.
func bypass2MethodValue(c tasks.Client, d time.Duration) {
	f := c.Start
	time.AfterFunc(d, func() { _, _ = f(ctx, kind, req) })
}

// bypass3Flush is the named function handed to time.AfterFunc.
func bypass3Flush() { _, _ = rc.Enqueue(kind, nil) }

// bypass3NamedFlush: time.AfterFunc(d, flush) with flush enqueuing.
func bypass3NamedFlush(d time.Duration) {
	time.AfterFunc(d, bypass3Flush)
}

// bypass3bLocalFlush: the same through a local variable holding the literal.
func bypass3bLocalFlush(d time.Duration) {
	flush := func() { _, _ = rc.Enqueue(kind, nil) }
	time.AfterFunc(d, flush)
}

// bypass4TickerLoop: a start in a loop that ranges over a ticker's channel.
func bypass4TickerLoop(st tasks.Stager, b *storage.Batch, d time.Duration) {
	for range time.NewTicker(d).C {
		_, _ = st.StartIn(ctx, b, kind, req)
	}
}

// bypass5Select: a start in a select that receives from time.After.
func bypass5Select(c tasks.Client, d time.Duration) {
	select {
	case <-time.After(d):
		_, _ = c.Start(ctx, kind, req)
	}
}

// startWrapper has Start's exact signature, so it is a way to hold a Client
// without naming its type.
type startWrapper interface {
	Start(ctx context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error)
}

// bypass7Wrapper: the start goes through the wrapper interface.
func bypass7Wrapper(w startWrapper, d time.Duration) {
	time.AfterFunc(d, func() { _, _ = w.Start(ctx, kind, req) })
}

// passPlainStart: a start that no timer gates.
func passPlainStart(c tasks.Client) {
	_, _ = c.Start(ctx, kind, req)
}

// passAfterFuncNoStart: a timer that starts nothing.
func passAfterFuncNoStart(d time.Duration) {
	time.AfterFunc(d, func() { fmt.Println("tick") })
}

// passTickerNoStart: a ticker loop that starts nothing.
func passTickerNoStart(d time.Duration) int {
	n := 0
	for range time.NewTicker(d).C {
		n++
		if n > 3 {
			break
		}
	}
	return n
}

// other has a Start of its own signature: not a start of a task kind.
type other struct{}

func (other) Start(name string) error { return nil }

// passOtherStart: a timer that calls a different Start.
func passOtherStart(o other, d time.Duration) {
	time.AfterFunc(d, func() { _ = o.Start("clue") })
}

// passDoneSelect: a select on a context and a plain channel, no timer.
func passDoneSelect(c tasks.Client, done <-chan struct{}) {
	select {
	case <-done:
	default:
		_, _ = c.Start(ctx, kind, req)
	}
}
