// file: core/internal/libraryhttp/reach_denyaudit_f709_test.go
// version: 1.0.0
// guid: 8b2f6c14-3e07-4a95-9d71-f0a5c3b8e426
// last-edited: 2026-11-28

package libraryhttp

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/internal/authz"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
)

// libraryhttp's refusal goes through rbac.RequireRequirement, so it is audited
// as core.permission.deny when the request's context carries the RBAC service
// (auth's middleware binds it with svc.Bind). It was an unaudited
// p.Perms.Satisfies refusal before round 3 (S3/S4); this is the cell that pins
// the change.

type denials struct {
	mu     sync.Mutex
	events []audit.Event
}

func (d *denials) Emit(_ context.Context, e audit.Event) {
	d.mu.Lock()
	d.events = append(d.events, e)
	d.mu.Unlock()
}
func (*denials) Record(context.Context, audit.Event) error { return errors.New("Emit only") }
func (*denials) RecordIn(context.Context, *storage.Batch, audit.Event) error {
	return errors.New("Emit only")
}

type emptyRoles struct{}

func (emptyRoles) GetRole(context.Context, rbac.RoleName) (*rbac.Role, error) {
	return nil, rbac.ErrUnknownRole
}

func (emptyRoles) ScanRoles(context.Context) iter.Seq2[*rbac.Role, error] {
	return func(func(*rbac.Role, error) bool) {}
}
func (emptyRoles) PutRole(*storage.Batch, *rbac.Role) error    { return errors.New("read-only") }
func (emptyRoles) DeleteRole(*storage.Batch, *rbac.Role) error { return errors.New("read-only") }

type noRevocations struct{}

func (noRevocations) Append(context.Context, *storage.Batch, journal.Revocation) error { return nil }
func (noRevocations) Gap(*storage.Batch, time.Time) error                              { return nil }

func TestBrowse_RefusalIsAudited(t *testing.T) {
	rec := &denials{}
	svc, err := rbac.New(context.Background(), rbac.Options{Source: "libraryhttp-test"}, rbac.Deps{
		Store: emptyRoles{}, Compile: authz.Compile, Audit: rec, Revocations: noRevocations{},
		NewBatch: func() *storage.Batch { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t, rootSpec("books-library", library.RoleLibrary))
	serve := func(p *auth.Principal) int {
		req := httptest.NewRequest(http.MethodGet, BasePath+"/browse", nil)
		req = req.WithContext(svc.Bind(auth.WithPrincipal(req.Context(), p), p.Perms))
		w := httptest.NewRecorder()
		r.srv.Handler().ServeHTTP(w, req)
		return w.Code
	}
	events := func() []audit.Event {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return append([]audit.Event(nil), rec.events...)
	}

	if code := serve(session("harvey", scopeBrowse)); code != http.StatusForbidden {
		t.Fatalf("a browse-only caller = %d, want 403", code)
	}
	got := events()
	if len(got) != 1 {
		t.Fatalf("a refusal emitted %d events %+v, want one", len(got), got)
	}
	if e := got[0]; e.Action != "core.permission.deny" || e.Outcome != audit.Denied || e.Permission != string(scopeSettings) {
		t.Errorf("event = {%s %v %q}, want core.permission.deny, denied, %s", e.Action, e.Outcome, e.Permission, scopeSettings)
	}

	if code := serve(session("lucius", operatorScopes()...)); code != http.StatusOK {
		t.Fatalf("a caller holding the seven scopes = %d, want 200", code)
	}
	if n := len(events()); n != 1 {
		t.Errorf("an admitted request left %d events, want the one refusal's", n)
	}
}
