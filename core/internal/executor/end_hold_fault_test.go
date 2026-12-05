// file: core/internal/executor/end_hold_fault_test.go
// version: 0.1.1
// guid: 5e2a9c71-3b84-4d06-a1f7-8c6d0e3b2954
// last-edited: 2026-11-28

package executor

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// moveFault refuses every Transition the installed predicate names, with the
// error it returns, and passes the rest through: a store whose disk fails for
// one kind of move only, without a double inside the storage engine. The
// terminal-only faultRuns cannot refuse a release (running to queued), a
// yield, or an abandon's fence bump; this can.
type moveFault struct {
	tasks.RunStore
	refuse atomic.Pointer[func(want tasks.Expect, next tasks.RunRecord) error]
}

func (f *moveFault) Transition(ctx context.Context, b *storage.Batch, id tasks.RunID, want tasks.Expect, next tasks.RunRecord) error {
	if p := f.refuse.Load(); p != nil {
		if err := (*p)(want, next); err != nil {
			return err
		}
	}
	return f.RunStore.Transition(ctx, b, id, want, next)
}

// refusing installs pred; a predicate returning nil lets the move through.
func (f *moveFault) refusing(pred func(want tasks.Expect, next tasks.RunRecord) error) {
	f.refuse.Store(&pred)
}
func (f *moveFault) heal() { f.refuse.Store(nil) }

// refuseTo refuses with errDisk every move into a state in states, except one
// whose Error satisfies allow (nil: none is allowed).
func refuseTo(allow func(string) bool, states ...tasks.RunState) func(tasks.Expect, tasks.RunRecord) error {
	return func(_ tasks.Expect, next tasks.RunRecord) error {
		for _, s := range states {
			if next.State == s && (allow == nil || !allow(next.Error)) {
				return errDisk
			}
		}
		return nil
	}
}

// faultRig is an executor whose run store can be made to refuse chosen moves,
// with its ERROR lines kept.
type faultRig struct {
	*harness
	faults *moveFault
	logs   *errLines
}

// newFaultRig boots defs over a moveFault store. run false leaves the
// dispatcher stopped, so a cell plays it: claim, release and abandon by hand.
func newFaultRig(t *testing.T, defs []tasks.Definition, run bool, edit func(*Options)) *faultRig {
	t.Helper()
	r := &faultRig{logs: &errLines{}, faults: &moveFault{}}
	fs := vfs.NewCrashableMem()
	stores, ks := bootStores(t, fs)
	r.harness = onStores(t, fs, stores, ks, defs, func(o *Options) {
		o.Logger = slog.New(r.logs)
		o.NewBatch = o.Stores.Runs.(batchOpener).NewBatch
		r.faults.RunStore = o.Stores.Runs
		o.Stores.Runs = r.faults
		o.Principal = principal
		if edit != nil {
			edit(o)
		}
	}, run)
	return r
}

// claim moves a freshly started run of kind to running, as the dispatcher's
// claim does, and returns the attempt it would register: no logger yet, not
// live. The attempt is registered in the executor's running set.
func (r *faultRig) claim(kind string, req tasks.StartRequest) (tasks.RunID, tasks.RunRecord, *attempt) {
	r.t.Helper()
	var id tasks.RunID
	if req.Actor == (tasks.Actor{}) {
		id = r.start(kind, req)
	} else {
		// A cell about the recorded actor (SameActorOnly) starts as that actor:
		// the harness's start records its own signed-in user.
		if req.Mode == tasks.ModeRequestUnset {
			req.Mode = tasks.ModeRequestLive
		}
		ref, err := r.x.Start(asKit(req.Actor), tasks.Kind(kind), req)
		if err != nil {
			r.t.Fatalf("start %s: %v", kind, err)
		}
		id = ref.ID
	}
	rec, err := r.e.move(context.Background(), id, func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
		next := cur
		next.State, next.Attempt, next.FenceEpoch = tasks.StateRunning, cur.Attempt+1, cur.FenceEpoch+1
		return next, tasks.RunEvent{Event: "claim"}, nil
	}, nil)
	if err != nil {
		r.t.Fatalf("claim: %v", err)
	}
	a := &attempt{e: r.e, d: r.e.defs[tasks.Kind(kind)], id: id, done: make(chan struct{})}
	r.e.mu.Lock()
	r.e.running[id] = a
	r.e.mu.Unlock()
	return id, rec, a
}

// attr is the value of key on the one ERROR record that names run id, or "" and
// false when there is none.
func (l *errLines) attr(id tasks.RunID, key string) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, rec := range l.recs {
		var val string
		var named, hit bool
		rec.Attrs(func(a slog.Attr) bool {
			if a.Value.String() == string(id) {
				named = true
			}
			if a.Key == key {
				val, hit = a.Value.String(), true
			}
			return true
		})
		if named && hit {
			return val, true
		}
	}
	return "", false
}

// queuedRuns counts the queued runs of kind.
func (r *faultRig) queuedRuns(kind string) int {
	r.t.Helper()
	n := 0
	for v, err := range r.x.Runs(context.Background(), tasks.RunQuery{Kinds: []tasks.Kind{tasks.Kind(kind)}, Limit: 50}) {
		if err != nil {
			r.t.Fatal(err)
		}
		if v.State == tasks.StateQueued {
			n++
		}
	}
	return n
}

// minimalText reports whether an Error is the minimal rung's constant text.
func minimalText(s string) bool { return strings.HasPrefix(s, "the run's end could not be stored (") }
