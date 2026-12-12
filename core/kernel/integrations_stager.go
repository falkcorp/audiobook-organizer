// file: core/kernel/integrations_stager.go
// guid: eeefdd65-f191-49df-9c81-9e2ccc1ae410

package kernel

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// lateStager is the tasks.Stager the ai Router is built with (F7-09 ruling R4,
// scope A gap G2). RouterOptions.Stager is fixed when NewRouter runs at P5, but
// the executor that stages runs is built at P7 (constructTasks), so the router
// gets this forwarder and the kernel binds it to the executor right after
// constructTasks. Until then, and on a boot that builds no executor, both
// methods refuse with errStagerNotBound and stage nothing, so core.ai.batch-poll
// fails closed exactly as it does with no Stager at all.
//
// Dark: nothing in the boot builds one until F7-09's flip passes it as
// integrationsInputs.Stager and binds it after constructTasks.
type lateStager struct {
	s atomic.Pointer[stagerBox]
}

// stagerBox holds the bound Stager: atomic.Pointer needs a concrete type.
type stagerBox struct{ s tasks.Stager }

// errStagerNotBound is a stage before the executor exists, or on a boot that
// builds none.
var errStagerNotBound = errors.New("kernel: no task executor is bound to stage runs yet (it is built at P7)")

// bind points the forwarder at s; a nil s (typed nil included) unbinds it, so
// a boot that tears the executor down can make every later stage refuse.
func (l *lateStager) bind(s tasks.Stager) {
	if isNil(s) {
		l.s.Store(nil)
		return
	}
	l.s.Store(&stagerBox{s: s})
}

func (l *lateStager) get() (tasks.Stager, error) {
	if b := l.s.Load(); b != nil {
		return b.s, nil
	}
	return nil, errStagerNotBound
}

// StartIn forwards tasks.Stager.StartIn to the bound executor.
func (l *lateStager) StartIn(ctx context.Context, b *storage.Batch, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	s, err := l.get()
	if err != nil {
		return tasks.RunRef{}, err
	}
	return s.StartIn(ctx, b, kind, req)
}

// WriteRuns forwards tasks.Stager.WriteRuns to the bound executor. Unbound, it
// neither opens a batch nor calls stage.
func (l *lateStager) WriteRuns(ctx context.Context, open func() *storage.Batch, stage func(ctx context.Context, b *storage.Batch) error) error {
	s, err := l.get()
	if err != nil {
		return err
	}
	return s.WriteRuns(ctx, open, stage)
}

var _ tasks.Stager = (*lateStager)(nil)
