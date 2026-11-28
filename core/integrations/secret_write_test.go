// file: core/integrations/secret_write_test.go
// version: 0.1.0
// guid: c8128d08-6fa5-4421-8cb0-5de241b45cf5
// last-edited: 2026-11-28

package integrations_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/integrationstest"
	"github.com/falkcorp/mediacore/internal/instancestore"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage/codec"
)

// The secret-write rule (F7-09 W-2): a Put that stores or clears a secret
// field needs the ProtectAdmin check and the role named admin, as HEAD's
// config write does for every top-level secret key (appconfig/write.go;
// config_handler.go configCanBridged; TestAPIKeyIsRefusedWhereASessionIsNot).
// core:integrations.manage alone, an API key, a custom role holding core:admin
// and the auth-disabled principal do not pass it. A write that touches no
// secret is not held to it, and Test sends body secrets without storing them.
// The same rule holds the move of an instance's destination while it stores a
// secret (HEAD's egress rule, appconfig/egress.go): the move would drop the
// secret, which is the clearing the write is refused. HEAD admits a webhook
// secret and a metadata source's credentials from any settings manager, so
// this is stricter than HEAD for those two kinds (see the todo.d fragment).

// noRowNoSecret fails t when a refused write left a row, a secret or an audit
// record behind.
func noRowNoSecret(t *testing.T, e *env) {
	t.Helper()
	if _, ok := e.stored(t, signalRef); ok {
		t.Error("the refused Put wrote a row")
	}
	if got := e.secret(t, signalRef, "password"); got != "" {
		t.Errorf("the refused Put stored a secret (%d bytes)", len(got))
	}
	if a := e.actions(t); len(a) != 0 {
		t.Errorf("the refused Put left audit records: %v", a)
	}
}

// Cell 1: an API key is refused a secret write even when it holds
// core:admin, and so is the clearing of a stored secret.
func TestPut_SecretWriteRefusedForAdminAPIKey(t *testing.T) {
	e := newEnv(t)
	r := e.registry(t, nil, nil)
	_, err := r.Put(apiKey(), signal("http://192.0.2.20/"), cred("alfred-1"))
	if !errors.Is(err, integrations.ErrForbidden) {
		t.Fatalf("an admin API key storing a secret: err = %v, want ErrForbidden", err)
	}
	noRowNoSecret(t, e)

	mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred("alfred-1"))
	clear := current(t, r, signalRef)
	clear.Settings = map[string]any{"channel": "gcpd", "url": "http://192.0.2.20/", "password": nil}
	if _, err := r.Put(apiKey(), clear, nil); !errors.Is(err, integrations.ErrForbidden) {
		t.Errorf("an admin API key clearing a secret: err = %v, want ErrForbidden", err)
	}
	if e.secret(t, signalRef, "password") != "alfred-1" {
		t.Error("the refused clear dropped the stored secret")
	}
}

// Cell 2: an interactive admin session stores a secret. A delegated admin
// session does too, because core's ProtectAdmin counts it (the owner's
// 2026-11-06 amendment) and HEAD's Actor.Interactive does the same.
func TestPut_SecretWriteAcceptedForInteractiveAdmin(t *testing.T) {
	e := newEnv(t)
	r := e.registry(t, nil, nil)
	mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred("alfred-1"))
	if got := e.secret(t, signalRef, "password"); got != "alfred-1" {
		t.Fatalf("the admin's secret was not stored (%d bytes)", len(got))
	}
	delegated := integrationstest.As(context.Background(), auth.MethodSessionDelegated, integrationstest.Manage, integrationstest.Admin)
	mustPut(t, delegated, r, current(t, r, signalRef), cred("alfred-2"))
	if got := e.secret(t, signalRef, "password"); got != "alfred-2" {
		t.Errorf("a delegated admin session's secret was not stored (%d bytes)", len(got))
	}
}

// Cell 3: the same admin API key still writes a non-secret field, and
// keeps a stored secret across the write (a ref or an empty value is no
// write).
func TestPut_NonSecretWriteAcceptedForAdminAPIKey(t *testing.T) {
	e := newEnv(t)
	r := e.registry(t, nil, nil)
	got := mustPut(t, apiKey(), r, signal("http://192.0.2.20/"), nil)
	if got.Origin != integrations.OriginAPI {
		t.Errorf("the key's write = %+v", got)
	}
	mustPut(t, admin(), r, current(t, r, signalRef), cred("alfred-1"))

	renamed := current(t, r, signalRef)
	renamed.Name = "renamed by a key"
	renamed.Settings = map[string]any{"channel": "arkham", "url": "http://192.0.2.20/", "password": secrets.RefTo("integrations.notify.gcpd-roof.password")}
	got = mustPut(t, apiKey(), r, renamed, nil)
	if got.Name != "renamed by a key" || got.Settings["channel"] != "arkham" {
		t.Errorf("the key's non-secret write = %+v", got)
	}
	if e.secret(t, signalRef, "password") != "alfred-1" {
		t.Error("a non-secret write by a key lost the stored secret")
	}
	empty := current(t, r, signalRef)
	empty.Settings = map[string]any{"channel": "gcpd", "url": "http://192.0.2.20/", "password": ""}
	mustPut(t, apiKey(), r, empty, map[string]secrets.Value{"password": secrets.NewValue("")})
	if e.secret(t, signalRef, "password") != "alfred-1" {
		t.Error("an empty secret value by a key was taken for a write")
	}
}

// Cell 4: a non-admin holder of core:integrations.manage, in an interactive
// session (a custom role), is refused a secret write; a Test with the same
// body secret is still allowed, since it stores nothing.
func TestPut_SecretWriteRefusedForManagerWithoutAdmin(t *testing.T) {
	e := newEnv(t)
	r := e.registry(t, nil, nil)
	if _, err := r.Put(manager(), signal("http://192.0.2.20/"), cred("alfred-1")); !errors.Is(err, integrations.ErrForbidden) {
		t.Fatalf("a manager storing a secret: err = %v, want ErrForbidden", err)
	}
	noRowNoSecret(t, e)
	if res, err := r.Test(manager(), signal("http://192.0.2.20/"), cred("alfred-1")); err != nil || !res.OK {
		t.Errorf("a manager's Test with a body secret = %+v, %v", res, err)
	}
	mustPut(t, manager(), r, signal("http://192.0.2.20/"), nil)
	if _, err := r.Put(manager(), current(t, r, signalRef), cred("alfred-2")); !errors.Is(err, integrations.ErrForbidden) {
		t.Errorf("a manager replacing a secret: err = %v, want ErrForbidden", err)
	}
}

// The auth-disabled principal never passes ProtectAdmin, so it cannot store a
// secret either. HEAD refuses the same write: with auth off no user holds the
// admin role (config_handler.go configCan reads core:admin from the signed-in
// user's roles), and there is no first-run grant under core identity.
func TestPut_SecretWriteRefusedForAuthOff(t *testing.T) {
	e := newEnv(t)
	r := e.registry(t, nil, nil)
	if _, err := r.Put(authOff(), signal("http://192.0.2.20/"), cred("alfred-1")); !errors.Is(err, integrations.ErrForbidden) {
		t.Fatalf("auth off storing a secret: err = %v, want ErrForbidden", err)
	}
	noRowNoSecret(t, e)
}

// customAdmin is an interactive session whose core:admin comes from a custom
// role: it holds the permission but not the role named admin. HEAD's config
// write does not count it as an admin (config_handler.go configCanBridged:
// "holding core:admin alone, as through a custom role, is not HEAD's admin"),
// so core's secret rule does not either.
func customAdmin() context.Context {
	return integrationstest.AsRoles(context.Background(), auth.MethodSession,
		[]rbac.RoleName{"night-watch"}, integrationstest.Manage, integrationstest.Admin)
}

// Cell 6: core:admin by a custom role is refused a secret write and the
// clearing of a stored secret, and it is still a manager: a non-secret write
// goes through. Without the role-name half of the rule this principal is
// taken for HEAD's admin.
func TestPut_SecretWriteRefusedForCustomAdminRole(t *testing.T) {
	e := newEnv(t)
	r := e.registry(t, nil, nil)
	if _, err := r.Put(customAdmin(), signal("http://192.0.2.20/"), cred("alfred-1")); !errors.Is(err, integrations.ErrForbidden) {
		t.Fatalf("a custom core:admin role storing a secret: err = %v, want ErrForbidden", err)
	}
	noRowNoSecret(t, e)

	mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred("alfred-1"))
	clear := current(t, r, signalRef)
	clear.Settings = map[string]any{"channel": "gcpd", "url": "http://192.0.2.20/", "password": nil}
	if _, err := r.Put(customAdmin(), clear, nil); !errors.Is(err, integrations.ErrForbidden) {
		t.Errorf("a custom core:admin role clearing a secret: err = %v, want ErrForbidden", err)
	}
	if e.secret(t, signalRef, "password") != "alfred-1" {
		t.Error("the refused clear dropped the stored secret")
	}
	renamed := current(t, r, signalRef)
	renamed.Name = "renamed by a custom role"
	if got := mustPut(t, customAdmin(), r, renamed, nil); got.Name != "renamed by a custom role" {
		t.Errorf("the custom role's non-secret write = %+v", got)
	}
}

// movedHosts are the writes that move the destination of signal's stored
// URL: away, and to a second host.
var movedHosts = []string{"http://192.0.2.66/", "http://192.0.2.77/"}

// Cell 7 (M2): a write that is not allowed to write secrets cannot move the
// destination of an instance that holds one. Today's alternative drops the
// stored secret on the move, so a principal refused password:null could move
// the URL away and back and destroy the secret. HEAD refuses the same move
// (appconfig/egress.go: a credential follows its URL). The refusal comes
// before any write: the row, the secret, the audit log and the outbound log
// are exactly as they were, and the unchanged URL is still a plain write.
func TestPut_DestinationMoveRefusedWhileSecretHeld(t *testing.T) {
	const stored = "http://192.0.2.20/"
	for name, caller := range map[string]func() context.Context{
		"manager":      manager,
		"admin key":    apiKey,
		"custom admin": customAdmin,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			r := e.registry(t, nil, nil)
			mustPut(t, admin(), r, signal(stored), cred("alfred-1"))
			rowBefore, _ := e.stored(t, signalRef)
			actionsBefore, sentBefore := e.actions(t), len(e.out.Sent())

			for _, to := range movedHosts {
				_, err := r.Put(caller(), withURL(current(t, r, signalRef), to), nil)
				if !errors.Is(err, integrations.ErrForbidden) {
					t.Fatalf("moving the URL to %s over a stored secret: err = %v, want ErrForbidden", to, err)
				}
			}
			if got := e.secret(t, signalRef, "password"); got != "alfred-1" {
				t.Errorf("the refused moves left %d bytes of the stored secret", len(got))
			}
			if row, _ := e.stored(t, signalRef); !reflect.DeepEqual(row, rowBefore) {
				t.Errorf("the refused moves changed the row: %+v", row)
			}
			if a := e.actions(t); !slices.Equal(a, actionsBefore) {
				t.Errorf("the refused moves left audit records: %v", a[len(actionsBefore):])
			}
			if n := len(e.out.Sent()); n != sentBefore {
				t.Errorf("the refused moves dialed: %d requests, want %d", n, sentBefore)
			}

			// Back at the stored URL is no destination change: the write goes
			// through and keeps the secret.
			back := current(t, r, signalRef)
			back.Name = "back where it was"
			mustPut(t, caller(), r, back, nil)
			if got := e.secret(t, signalRef, "password"); got != "alfred-1" {
				t.Errorf("a write at the stored URL lost the secret (%d bytes)", len(got))
			}
			if a := lastAction(t, e); a != "core.integration.update" {
				t.Errorf("a write at the stored URL = %q, want a plain update", a)
			}
		})
	}
}

// Cell 8 (M2): the same move by an interactive admin is the admin's call: the
// secret is dropped, never carried to the new host, and the write is audited
// as a destination change.
func TestPut_DestinationMoveDropsSecretForAdmin(t *testing.T) {
	e := newEnv(t)
	r := e.registry(t, nil, nil)
	mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred("alfred-1"))
	mustPut(t, admin(), r, withURL(current(t, r, signalRef), "http://192.0.2.66/"), nil)
	if a := lastAction(t, e); a != "core.integration.change_url secrets_dropped" {
		t.Errorf("audit = %q", a)
	}
	if got := e.secret(t, signalRef, "password"); got != "" {
		t.Errorf("the secret followed the URL (%d bytes)", len(got))
	}
}

// Cell 9 (M2): with no stored secret a destination move is free for a
// manager, as before (SEC2-7): there is nothing for it to send or drop.
func TestPut_DestinationMoveWithoutSecretAllowedForManager(t *testing.T) {
	e := newEnv(t)
	r := e.registry(t, nil, nil)
	mustPut(t, manager(), r, signal("http://192.0.2.20/"), nil)
	mustPut(t, manager(), r, withURL(current(t, r, signalRef), "http://192.0.2.66/"), nil)
	if a := lastAction(t, e); a != "core.integration.change_url" {
		t.Errorf("audit = %q", a)
	}
}

// Cell 10 (M2): repairing a malformed row deletes the secret record that sits
// under the instance's name (the row cannot say which destination the secret
// was written for). A write that may not clear secrets is refused while such
// a record exists; an interactive admin repairs it and the record goes.
func TestPut_MalformedRepairRefusedWhileSecretRecordHeld(t *testing.T) {
	e := newEnv(t)
	mustPut(t, admin(), e.registry(t, nil, nil), signal("http://192.0.2.20/"), cred("alfred-1"))
	raw, err := codec.JSON[map[string]any](1).Encode(map[string]any{
		"kind": "notify", "instance": "gcpd-roof", "adapter": "hello.batsignal", "enabled": "yes", "origin": "ui", "version": 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeRaw(t, e.ks, instancestore.RowKey(string(signalRef.Kind), string(signalRef.Instance)), raw)
	r := e.registry(t, nil, nil)

	repair := signal("http://192.0.2.66/")
	repair.Version = 7
	for name, caller := range map[string]func() context.Context{"manager": manager, "admin key": apiKey, "custom admin": customAdmin} {
		if _, err := r.Put(caller(), repair, nil); !errors.Is(err, integrations.ErrForbidden) {
			t.Fatalf("%s repairing a malformed row over a secret record: err = %v, want ErrForbidden", name, err)
		}
	}
	if got := e.secret(t, signalRef, "password"); got != "alfred-1" {
		t.Fatalf("the refused repairs left %d bytes of the secret record", len(got))
	}
	mustPut(t, admin(), r, repair, nil)
	if got := e.secret(t, signalRef, "password"); got != "" {
		t.Errorf("an admin's repair kept the old record (%d bytes)", len(got))
	}
}
