// file: internal/booklock/try.go
// guid: 1e659a73-37a0-4d9e-b04b-d8b839890a5c

package booklock

import (
	"context"
	"errors"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
)

// TryHold is Hold that never waits: it takes every book in ids (core refs,
// then scan locks, in Hold's order) if all of them are free now, and returns
// ok false, holding nothing, if any one is held. A batch uses it for a first
// pass that sets busy books aside instead of parking a worker on each (the
// two-pass organize, batch-apply-candidates).
//
// The core half asks for the refs on an already-cancelled context. Both run
// hosts (the executor's ref table and taskstest.FakeRun) take a set that has
// no conflict before they look at the context, and return the context's error
// only when they would have had to wait; TestTryHold_* pins that.
func TryHold(ctx context.Context, ids ...string) (release func(), ok bool, err error) {
	set := Set(ids...)
	if len(set) == 0 {
		return func() {}, true, nil
	}
	now, cancel := context.WithCancel(ctx)
	cancel()
	relCore, err := tasks.LockRefs(now, Refs(set)...)
	switch {
	case errors.Is(err, tasks.ErrNoRunContext):
		relCore = func() {}
	case err != nil && ctx.Err() == nil && errors.Is(err, context.Canceled):
		// Our own cancel: a ref is held by someone else.
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	hold, free := scanlock.Books.TryLockSet(set)
	if !free {
		relCore()
		return nil, false, nil
	}
	return func() {
		hold.Release()
		relCore()
	}, true, nil
}
