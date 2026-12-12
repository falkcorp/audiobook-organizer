// file: internal/books/identity_atoms_route_boot_test.go
// guid: 3e9b6a12-d4c7-4f50-8b21-a6f0c93e7d58

package books

import (
	"context"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/app"
	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/server/legacyauth"
)

// The checks HEAD wrote as "holds every atom" under core identity (F4-08 B10y,
// item 4 cause A). The bridge resolves an atom through the atom table's Route;
// playlists.create's was zero (no HEAD route enforces it), so nobody held it,
// and every all-atoms check refused everyone: APIKeyMayActAsAdmin (an admin's
// key on the RequireAdmin routes) and the Repairs unknown-fixer scope (the
// admin session on a run whose fixer this build does not register). Each cell
// below fails when the Route goes back to zero.

// TestAtomBoot_AdminKeyActsAsAdminOnTheRequireAdminRoutes: an API key of the
// admin holding core:admin (what the cutover writes for HEAD's key:admin:every
// and key:admin:empty, m3 keyScopes) is admitted on RequireAdmin routes, as
// HEAD's APIKeyMayActAsAdmin admitted it (origin/main
// middleware/auth.go:537-567).
func TestAtomBoot_AdminKeyActsAsAdminOnTheRequireAdminRoutes(t *testing.T) {
	r := bootAccess(t, nil, nil)
	admin := newCoreAdmin(t, r)
	raw, _ := admin.mintKey("batman-utility-belt", []string{"core:admin"})
	for _, path := range []string{"/api/v1/cache/stats/keys", "/api/v1/admin/debug/edits"} {
		rec := withKey(r, http.MethodGet, path, raw)
		if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
			t.Errorf("GET %s with the admin's key: %d %s; HEAD's APIKeyMayActAsAdmin admitted it", path, rec.Code, credExcerpt(rec))
		}
		t.Logf("cell GET %s key:admin(core:admin): %d", path, rec.Code)
	}
}

// TestAtomBoot_AdminSessionMayApproveARunOfAnUnregisteredFixer: a Repairs run
// whose fixer this build does not register needs every permission there is
// (opaccess fixerPermitted, auth.All()); the admin holds them all, so the
// approve passes the run's access check, as at HEAD, and reaches the handler's
// own answer. Refused, it is 403 "this run belongs to a Repairs fixer you may
// not use".
func TestAtomBoot_AdminSessionMayApproveARunOfAnUnregisteredFixer(t *testing.T) {
	// Under the tasks flip M4 imports HEAD's run at boot as kind
	// books.repairs.batman-retired-gadget, whose View is importedKindView's
	// auth.All() arm, and the approve is core's (F5-18 step 5): it answers 404
	// tasks.run_not_found to a caller who may not view the run, so a 404 with
	// that code is the refusal here too.
	fx := newFlipFixture(t, func(s *database.PebbleStore) {
		require.NoError(t, s.InsertRunV3(database.RunRecord{
			SchemaVersion: 3, ID: "run-batcomputer-plan", DefID: repairs.PlanOpID,
			Kind: "op", Mode: "live", Trigger: "manual", Params: json.RawMessage(`{"fixer_id":"batman-retired-gadget"}`),
		}))
	}, "")
	r := runComposedIn(t, fx.stateDir, func(cfg *config.Config) {
		cfg.EnableAuth = true
		cfg.DatabasePath = fx.dbPath
		libroot.SetForTest(t, fx.dbDir)
	}, nil, func(o *app.Options) {
		o.StorageFS = storage.FS{}
		o.StateDir = fx.stateDir
		o.Env = []string{storagePathEnv + "=" + fx.dbPath}
		require.NoError(t, os.WriteFile(database.EncryptionKeyPath(fx.stateDir), fx.key, 0o600))
	}, nil)
	deadline := time.Now().Add(2 * time.Minute)
	for {
		ready, err := shapedReady(r.composed)
		require.NoError(t, err)
		if ready {
			break
		}
		require.True(t, time.Now().Before(deadline), "/health never reported ready")
		time.Sleep(50 * time.Millisecond)
	}
	admin := newCoreAdmin(t, r)
	do := func(method, path, body string, addr int) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.RemoteAddr = "192.0.2." + strconv.Itoa(addr) + ":41000"
		req.AddCookie(admin.cookie)
		rec := httptest.NewRecorder()
		r.app.Handler().ServeHTTP(rec, req)
		return rec
	}
	list := do(http.MethodGet, "/api/core/v1/tasks/runs?limit=500", "", 10)
	require.Equal(t, http.StatusOK, list.Code, credExcerpt(list))
	var out struct {
		Runs []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"runs"`
	}
	require.NoError(t, json.Unmarshal(list.Body.Bytes(), &out))
	id := ""
	for _, run := range out.Runs {
		if run.Kind == "books.repairs.batman-retired-gadget" {
			id = run.ID
		}
	}
	require.NotEmpty(t, id, "M4 did not import the run of the unregistered fixer, or the admin may not view it: %s", credExcerpt(list))
	rec := do(http.MethodPost, "/api/core/v1/tasks/runs/"+id+"/approve", `{}`, 11)
	t.Logf("cell POST /api/core/v1/tasks/runs/:id/approve session:admin: %d %s", rec.Code, credExcerpt(rec))
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden ||
		(rec.Code == http.StatusNotFound && strings.Contains(rec.Body.String(), "run_not_found")) {
		t.Errorf("the admin session approving a run of an unregistered fixer: %d %s; HEAD's admin held every permission", rec.Code, credExcerpt(rec))
	}
}

// atomSetChecker holds exactly its scopes.
type atomSetChecker []rbac.Permission

func (s atomSetChecker) Has(p rbac.Permission) bool { return slices.Contains(s, p) }
func (s atomSetChecker) Satisfies(r rbac.Requirement) bool {
	ps := r.Permissions()
	if r.Kind() != rbac.KindAllOf || len(ps) == 0 {
		return false
	}
	for _, p := range ps {
		if !s.Has(p) {
			return false
		}
	}
	return true
}
func (atomSetChecker) Confined() bool                { return false }
func (s atomSetChecker) Concrete() []rbac.Permission { return s }

// TestAtomResolver_EditorCanCreatePlaylists: through books' own atom table, the
// in-handler bridge answers Can(playlists.create) for a session that holds
// books:playlists.create (HEAD's editor role held the atom, internal/auth
// seed.go), and refuses one that does not.
func TestAtomResolver_EditorCanCreatePlaylists(t *testing.T) {
	user := &database.User{ID: "u-robin", Username: "robin", Status: "active"}
	b, err := legacyauth.New(newAtomResolver(), func(context.Context, coreauth.UserID) (*database.User, error) { return user, nil }, nil)
	require.NoError(t, err)
	ctxWith := func(c rbac.Checker) context.Context {
		p := &coreauth.Principal{Method: coreauth.MethodSession, Perms: c,
			User: &coreauth.User{ID: coreauth.UserID(user.ID), Username: user.Username, Status: coreauth.StatusActive}}
		return rbac.WithChecker(coreauth.WithPrincipal(context.Background(), p), c)
	}
	editor := atomSetChecker{"books:view", "core:tasks.view", "books:edit", "books:playlists.create"}
	if !b.Can(ctxWith(editor), "playlists.create") {
		t.Error("an editor holding books:playlists.create: Can(playlists.create) = false; HEAD's editor held the atom")
	}
	if b.Can(ctxWith(atomSetChecker{"books:view", "core:tasks.view"}), "playlists.create") {
		t.Error("a viewer without books:playlists.create: Can(playlists.create) = true")
	}
}
