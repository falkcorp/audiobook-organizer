// file: core/internal/integrationhttp/reach_denyaudit_f709_test.go
// version: 1.0.0
// guid: 5d0e7a41-92c3-4f68-b1a7-3c8e0d96f254
// last-edited: 2026-11-28

package integrationhttp

import (
	"context"
	"errors"
	"iter"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/internal/authz"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
)

// A refusal by the handlers' backstop is audited as stage 13's is
// (core.permission.deny, 05-rbac), because guardPerm asks rbac.RequireRequirement
// and production auth binds the RBAC service into ctx. The cells need that
// service bound by the stage-12 fake, over a recorder of what it emits. The
// service's role store is never read: it is not frozen, and the callers' checkers
// come from authz.Compile directly.

// denyAudit records the events rbac.Service emits for a denial, in order.
type denyAudit struct {
	mu     sync.Mutex
	events []audit.Event
}

func (d *denyAudit) Emit(_ context.Context, e audit.Event) {
	d.mu.Lock()
	d.events = append(d.events, e)
	d.mu.Unlock()
}

func (*denyAudit) Record(context.Context, audit.Event) error {
	return errors.New("denyAudit records Emit only")
}

func (*denyAudit) RecordIn(context.Context, *storage.Batch, audit.Event) error {
	return errors.New("denyAudit records Emit only")
}

// seen is a copy of the events emitted so far.
func (d *denyAudit) seen() []audit.Event {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]audit.Event(nil), d.events...)
}

// noRoles is a role store with no roles.
type noRoles struct{}

func (noRoles) GetRole(context.Context, rbac.RoleName) (*rbac.Role, error) {
	return nil, rbac.ErrUnknownRole
}

func (noRoles) ScanRoles(context.Context) iter.Seq2[*rbac.Role, error] {
	return func(func(*rbac.Role, error) bool) {}
}
func (noRoles) PutRole(*storage.Batch, *rbac.Role) error { return errors.New("noRoles is read-only") }
func (noRoles) DeleteRole(*storage.Batch, *rbac.Role) error {
	return errors.New("noRoles is read-only")
}

type noJournal struct{}

func (noJournal) Append(context.Context, *storage.Batch, journal.Revocation) error { return nil }
func (noJournal) Gap(*storage.Batch, time.Time) error                              { return nil }

// newDenyService is the RBAC service stage 12 binds into a request's context,
// and the recorder of the denials it emits.
func newDenyService(t testing.TB) (*rbac.Service, *denyAudit) {
	t.Helper()
	rec := &denyAudit{}
	svc, err := rbac.New(context.Background(), rbac.Options{Source: "integrationhttp-test"}, rbac.Deps{
		Store: noRoles{}, Compile: authz.Compile, Audit: rec, Revocations: noJournal{},
		NewBatch: func() *storage.Batch { return nil },
	})
	if err != nil {
		t.Fatalf("rbac.New: %v", err)
	}
	return svc, rec
}
