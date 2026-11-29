// file: core/integrations/secret_destroy_test.go
// version: 0.1.0
// guid: 3b5f0a52-1c2d-4e7a-9a66-5d8e0f7b2c14
// last-edited: 2026-11-28

package integrations_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/internal/instancestore"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/codec"
)

// The destroy paths of the secret rule (F7-09 W-2, review round 2). The rule
// is that a writer without secret rights (writer.secrets: core:admin, an
// interactive principal and the role named admin) never destroys a stored
// secret record. A Put that clears one or moves its destination was already
// refused (secret_write_test.go). These cells close the three paths that
// reached the same records another way: a Put that creates an instance over
// records no row accounts for, a Delete, and the sequence of the two that
// defeated the malformed-row repair rule (Cell 10): delete the malformed row,
// then create the instance, which deletes the record under it.

// unrulyCallers are the writers the secret rule refuses: no sign-in, an API
// key, a manager, and an admin whose rights come from a custom role.
var unrulyCallers = map[string]func() context.Context{
	"manager":      manager,
	"admin key":    apiKey,
	"custom admin": customAdmin,
	"auth off":     authOff,
}

// leaveRecord stores a secret record under ref's field with no instance row
// to account for it, as one outliving its row sits.
func leaveRecord(t *testing.T, e *env, ref integrations.Ref, field, value string) {
	t.Helper()
	ctx := context.Background()
	b := e.ks.NewBatch()
	defer func() { _ = b.Close() }()
	w := secrets.Write{Name: secrets.Name("integrations." + string(ref.Kind) + "." + string(ref.Instance) + "." + field), Value: secrets.NewValue(value), By: "test"}
	if err := e.secrets.Stage(ctx, b, w); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(ctx, storage.Sync); err != nil {
		t.Fatal(err)
	}
}

// malformRow replaces signalRef's row with one that does not decode, at
// version 7: its settings name no secret.
func malformRow(t *testing.T, e *env) {
	t.Helper()
	raw, err := codec.JSON[map[string]any](1).Encode(map[string]any{
		"kind": "notify", "instance": "gcpd-roof", "adapter": "hello.batsignal", "enabled": "yes", "origin": "ui", "version": 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeRaw(t, e.ks, instancestore.RowKey(string(signalRef.Kind), string(signalRef.Instance)), raw)
}

// untouched is what a refused write leaves as it found it.
type untouched struct {
	row     integrations.StoredInstance
	hadRow  bool
	secret  string
	actions []string
	sent    int
}

func snapshotOf(t *testing.T, e *env) untouched {
	t.Helper()
	row, ok := e.stored(t, signalRef)
	return untouched{row: row, hadRow: ok, secret: e.secret(t, signalRef, "password"), actions: e.actions(t), sent: len(e.out.Sent())}
}

// assertUntouched fails t when the refused write changed the row, the
// secret, the audit log or dialed.
func (u untouched) assertUntouched(t *testing.T, e *env) {
	t.Helper()
	got := snapshotOf(t, e)
	if got.hadRow != u.hadRow || !reflect.DeepEqual(got.row, u.row) {
		t.Errorf("the refused write changed the row: %+v", got.row)
	}
	if got.secret != u.secret {
		t.Errorf("the refused write changed the secret record: %d bytes, was %d", len(got.secret), len(u.secret))
	}
	if !slices.Equal(got.actions, u.actions) {
		t.Errorf("the refused write left audit records: %v", got.actions[len(u.actions):])
	}
	if got.sent != u.sent {
		t.Errorf("the refused write dialed: %d requests, want %d", got.sent, u.sent)
	}
}

// Cell 11 (P2): a create over secret records no row accounts for is refused
// for a writer without secret rights. Without the refusal, planPut deletes
// every record under the new instance's secret fields, a destruction the
// writer is refused as a clear. The refusal comes before any write or dial.
func TestPut_CreateOverSecretRecordRefused(t *testing.T) {
	for name, caller := range unrulyCallers {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			r := e.registry(t, nil, nil)
			leaveRecord(t, e, signalRef, "password", "alfred-1")
			before := snapshotOf(t, e)
			if before.secret != "alfred-1" || before.hadRow {
				t.Fatalf("setup: row %v, secret %d bytes", before.hadRow, len(before.secret))
			}
			if _, err := r.Put(caller(), signal("http://192.0.2.20/"), nil); !errors.Is(err, integrations.ErrForbidden) {
				t.Fatalf("%s creating over a stored secret record: err = %v, want ErrForbidden", name, err)
			}
			before.assertUntouched(t, e)
		})
	}
}

// Cell 12 (P2): the interactive admin with the admin role may create over the
// record: it is deleted, never revived for the new instance (the Put stores
// no secret of its own). A create with no record under it is free for a
// manager (Cell 9's twin, and every create elsewhere).
func TestPut_CreateOverSecretRecordAllowedForInteractiveAdmin(t *testing.T) {
	e := newEnv(t)
	r := e.registry(t, nil, nil)
	leaveRecord(t, e, signalRef, "password", "alfred-1")
	mustPut(t, admin(), r, signal("http://192.0.2.20/"), nil)
	if got := e.secret(t, signalRef, "password"); got != "" {
		t.Errorf("the record survived the admin's create or was revived (%d bytes)", len(got))
	}
	if a := lastAction(t, e); a != "core.integration.create secrets_dropped" {
		t.Errorf("audit = %q, want the create recording that it removed a record", a)
	}

	e2 := newEnv(t)
	r2 := e2.registry(t, nil, nil)
	mustPut(t, manager(), r2, signal("http://192.0.2.20/"), nil)
	if a := lastAction(t, e2); a != "core.integration.create" {
		t.Errorf("audit = %q, want a create that removed nothing to say so", a)
	}
}

// Cell 13 (P1): a writer without secret rights cannot delete an instance that
// has a stored secret record. The delete would remove the record, which that
// writer is refused as a Put's clear. Row, record, audit log and outbound log
// are exactly as they were.
func TestDelete_RefusedWhileSecretHeld(t *testing.T) {
	for name, caller := range unrulyCallers {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			r := e.registry(t, nil, nil)
			mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred("alfred-1"))
			before := snapshotOf(t, e)
			if err := r.Delete(caller(), signalRef); !errors.Is(err, integrations.ErrForbidden) {
				t.Fatalf("%s deleting an instance that holds a secret: err = %v, want ErrForbidden", name, err)
			}
			before.assertUntouched(t, e)
			if _, ok := r.Config(signalRef); !ok {
				t.Error("the refused delete removed the served instance")
			}
		})
	}
}

// Cell 14 (P1): the interactive admin with the role deletes it, record
// included, in one audited step; and an instance with no secret record is
// deleted by a manager as before.
func TestDelete_AllowedForInteractiveAdminAndWithoutSecret(t *testing.T) {
	e := newEnv(t)
	r := e.registry(t, nil, nil)
	mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred("alfred-1"))
	if err := r.Delete(admin(), signalRef); err != nil {
		t.Fatalf("an interactive admin's Delete: %v", err)
	}
	if got := e.secret(t, signalRef, "password"); got != "" {
		t.Errorf("the delete left the record (%d bytes)", len(got))
	}
	if a := lastAction(t, e); a != "core.integration.delete" {
		t.Errorf("audit = %q", a)
	}

	mustPut(t, manager(), r, signal("http://192.0.2.20/"), nil)
	if err := r.Delete(manager(), signalRef); err != nil {
		t.Errorf("a manager's Delete of an instance with no secret: %v", err)
	}
}

// Cell 15 (P1): a malformed row's settings name no secret, so the delete must
// find its record by the instance's own prefix (the kind's adapters' secret
// fields). Today the delete leaves it orphaned. A writer without secret rights
// is refused while the record exists, and the interactive admin's delete
// removes it with the row.
func TestDelete_MalformedRowRefusedWhileSecretRecordHeld(t *testing.T) {
	for name, caller := range unrulyCallers {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			mustPut(t, admin(), e.registry(t, nil, nil), signal("http://192.0.2.20/"), cred("alfred-1"))
			malformRow(t, e)
			r := e.registry(t, nil, nil)
			before := snapshotOf(t, e)
			if before.row.Malformed == "" {
				t.Fatal("setup: the row decodes")
			}
			if err := r.Delete(caller(), signalRef); !errors.Is(err, integrations.ErrForbidden) {
				t.Fatalf("%s deleting a malformed row over a secret record: err = %v, want ErrForbidden", name, err)
			}
			before.assertUntouched(t, e)
		})
	}
	e := newEnv(t)
	mustPut(t, admin(), e.registry(t, nil, nil), signal("http://192.0.2.20/"), cred("alfred-1"))
	malformRow(t, e)
	r := e.registry(t, nil, nil)
	if err := r.Delete(admin(), signalRef); err != nil {
		t.Fatalf("an interactive admin deleting a malformed row: %v", err)
	}
	if got := e.secret(t, signalRef, "password"); got != "" {
		t.Errorf("the admin's delete orphaned the record (%d bytes)", len(got))
	}
	if _, ok := e.stored(t, signalRef); ok {
		t.Error("the admin's delete left the malformed row")
	}
}

// Cell 16 (P3): the sequence that defeated Cell 10. A writer without secret
// rights deletes a malformed row (its record stays, orphaned), then creates the
// instance, which deletes the record under it. The sequence is refused at the
// first step that would destroy; the second step, tried anyway, is refused
// too, and the record survives both with nothing audited.
func TestSequence_MalformedDeleteThenCreateCannotDestroyRecord(t *testing.T) {
	for name, caller := range unrulyCallers {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			mustPut(t, admin(), e.registry(t, nil, nil), signal("http://192.0.2.20/"), cred("alfred-1"))
			malformRow(t, e)
			r := e.registry(t, nil, nil)
			before := snapshotOf(t, e)

			if err := r.Delete(caller(), signalRef); !errors.Is(err, integrations.ErrForbidden) {
				t.Fatalf("step 1, delete the malformed row: err = %v, want ErrForbidden", err)
			}
			repair := signal("http://192.0.2.66/")
			repair.Version = 7
			if _, err := r.Put(caller(), repair, nil); !errors.Is(err, integrations.ErrForbidden) {
				t.Errorf("step 2, repair or create over the record: err = %v, want ErrForbidden", err)
			}
			if _, err := r.Put(caller(), signal("http://192.0.2.66/"), nil); err == nil {
				t.Error("step 2, a create over the malformed row succeeded")
			}
			before.assertUntouched(t, e)
		})
	}
}

// Cell 17 (n2): a malformed row's repair may name a different adapter of the
// kind than the row had (adapterFor allows it). The records the row's own
// adapter wrote sit under that adapter's field names, not the named one's, so
// checking the named adapter's fields alone finds none and the repair goes
// through, orphaning a record that a later create then destroys. Any record
// under the instance's prefix, under any adapter of the kind, refuses it.
func TestPut_MalformedRepairNamingOtherAdapterRefusedWhileRecordHeld(t *testing.T) {
	e := newEnv(t)
	mustPut(t, admin(), e.registry(t, nil, nil), signal("http://192.0.2.20/"), cred("alfred-1"))
	malformRow(t, e)
	r := owlRegistry(t, e)
	before := snapshotOf(t, e)
	repair := integrations.InstanceConfig{
		Ref: signalRef, Adapter: owlcourt, Name: "Court of Owls", Enabled: true, Version: 7,
		Settings: map[string]any{"url": "http://192.0.2.66/"},
	}
	for name, caller := range unrulyCallers {
		if _, err := r.Put(caller(), repair, nil); !errors.Is(err, integrations.ErrForbidden) {
			t.Fatalf("%s repairing with another adapter over a record under hello.batsignal's field: err = %v, want ErrForbidden", name, err)
		}
	}
	before.assertUntouched(t, e)
	if err := r.Delete(manager(), signalRef); !errors.Is(err, integrations.ErrForbidden) {
		t.Errorf("a manager's Delete over that record: err = %v, want ErrForbidden", err)
	}
	before.assertUntouched(t, e)
}

// Cell 19: the stored-refs half of the enumeration behind the delete rule. A
// readable row of an adapter this binary lacks (ReasonAdapterNotInBinary) holds
// its record under a field no registered adapter declares, so only the
// settings' own refs reach it. A writer without secret rights is refused and
// the record survives; an interactive admin deletes it with the row.
func TestDelete_UnknownAdapterRecordFoundByStoredRefs(t *testing.T) {
	setup := func(t *testing.T) (*env, *integrations.Registry) {
		t.Helper()
		e := newEnv(t)
		owl := owlRegistry(t, e)
		mustPut(t, admin(), owl, integrations.InstanceConfig{
			Ref: signalRef, Adapter: owlcourt, Name: "Court of Owls", Enabled: true,
			Settings: map[string]any{"url": "http://192.0.2.20/"},
		}, map[string]secrets.Value{"token": secrets.NewValue("alfred-1")})
		r := e.registry(t, nil, nil)
		row, ok := e.stored(t, signalRef)
		if !ok || row.Malformed != "" {
			t.Fatalf("setup: row = %+v, ok = %v", row, ok)
		}
		if h, _ := r.Health(context.Background(), signalRef); h.Message != integrations.ReasonAdapterNotInBinary {
			t.Fatalf("setup: health = %+v, want the adapter missing from this binary", h)
		}
		return e, r
	}
	for name, caller := range unrulyCallers {
		t.Run(name, func(t *testing.T) {
			e, r := setup(t)
			if err := r.Delete(caller(), signalRef); !errors.Is(err, integrations.ErrForbidden) {
				t.Fatalf("%s deleting a row of an adapter not in this binary: err = %v, want ErrForbidden", name, err)
			}
			if got := e.secret(t, signalRef, "token"); got != "alfred-1" {
				t.Errorf("the refused delete changed the record: %q", got)
			}
			if _, ok := e.stored(t, signalRef); !ok {
				t.Error("the refused delete removed the row")
			}
		})
	}
	e, r := setup(t)
	if err := r.Delete(admin(), signalRef); err != nil {
		t.Fatalf("an interactive admin's delete: %v", err)
	}
	if got := e.secret(t, signalRef, "token"); got != "" {
		t.Errorf("the admin's delete left the record (%d bytes)", len(got))
	}
}

// Cell 20: a repair or create by a writer with secret rights removes every
// record under the instance, including one under another adapter's field than
// the adapter it writes. A record left behind stays unreferenced and would
// refuse every later delete by a writer without secret rights.
func TestPut_AdminRepairRemovesRecordsOfOtherAdapters(t *testing.T) {
	e := newEnv(t)
	mustPut(t, admin(), e.registry(t, nil, nil), signal("http://192.0.2.20/"), cred("alfred-1"))
	malformRow(t, e)
	r := owlRegistry(t, e)
	repair := integrations.InstanceConfig{
		Ref: signalRef, Adapter: owlcourt, Name: "Court of Owls", Enabled: true, Version: 7,
		Settings: map[string]any{"url": "http://192.0.2.66/"},
	}
	mustPut(t, admin(), r, repair, nil)
	if got := e.secret(t, signalRef, "password"); got != "" {
		t.Errorf("the repair left the record under the old adapter's field (%d bytes)", len(got))
	}
	if a := lastAction(t, e); a != "core.integration.update secrets_dropped" {
		t.Errorf("audit = %q, want the repair recording that it removed a record of another adapter", a)
	}
	if err := r.Delete(manager(), signalRef); err != nil {
		t.Errorf("a manager's delete of the repaired instance, which holds no secret: %v", err)
	}
}

// requireSecretKept fails t unless ref's stored password is want and the
// row's own ref resolves to it.
func requireSecretKept(t *testing.T, e *env, want string) {
	t.Helper()
	if got := e.secret(t, signalRef, "password"); got != want {
		t.Errorf("stored secret = %q, want %q (the delete pass removed the record this write stored)", got, want)
	}
	row, ok := e.stored(t, signalRef)
	if !ok {
		t.Fatal("no row")
	}
	ref, isRef := row.Config.Settings["password"].(secrets.Ref)
	if !isRef || string(ref.Name()) != "integrations.notify.gcpd-roof.password" {
		t.Errorf("the row's password = %v, want a ref to the instance's own record", row.Config.Settings["password"])
	}
}

// Cell 21 (dedup): a write that stores a secret under a field whose name a
// leftover record already holds must not also delete it. The loop stages the
// new value; the pass that removes every record under the instance skips the
// names already planned, else its delete follows the write and the secret the
// request stored is gone with a row that points at it.
func TestPut_AdminCreateStoringSecretOverLeftoverRecordKeepsIt(t *testing.T) {
	e := newEnv(t)
	r := e.registry(t, nil, nil)
	leaveRecord(t, e, signalRef, "password", "joker-1")
	mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred("alfred-2"))
	requireSecretKept(t, e, "alfred-2")
}

// Cell 22 (dedup): the same for the repair of a malformed row.
func TestPut_AdminRepairStoringSecretOverRecordKeepsIt(t *testing.T) {
	e := newEnv(t)
	mustPut(t, admin(), e.registry(t, nil, nil), signal("http://192.0.2.20/"), cred("alfred-1"))
	malformRow(t, e)
	r := e.registry(t, nil, nil)
	repair := signal("http://192.0.2.20/")
	repair.Version = 7
	mustPut(t, admin(), r, repair, cred("alfred-2"))
	requireSecretKept(t, e, "alfred-2")
}

// Cell 23 (prefix filter): the records an instance owns are the ones under
// its own prefix. A readable row whose settings carry a ref under ANOTHER
// instance's name (a row written outside the Registry) must not make a
// delete count, or remove, that instance's record.
func TestDelete_TamperedRefToOtherInstanceNeitherCountedNorRemoved(t *testing.T) {
	setup := func(t *testing.T) (*env, *integrations.Registry) {
		t.Helper()
		e := newEnv(t)
		r := e.registry(t, nil, nil)
		perch := signal("http://192.0.2.30/")
		perch.Ref = perchRef
		mustPut(t, admin(), r, perch, cred("alfred-2"))
		mustPut(t, manager(), r, signal("http://192.0.2.20/"), nil)
		rewriteRow(t, e, signalRef, func(row *integrations.StoredInstance) {
			s := maps.Clone(row.Config.Settings)
			s["password"] = secrets.RefTo("integrations.notify.wayne-perch.password")
			row.Config.Settings = s
		})
		return e, e.registry(t, nil, nil)
	}
	for name, caller := range map[string]func() context.Context{"manager": manager, "admin": admin} {
		t.Run(name, func(t *testing.T) {
			e, r := setup(t)
			if err := r.Delete(caller(), signalRef); err != nil {
				t.Fatalf("%s deleting an instance whose own records are none: %v", name, err)
			}
			if got := e.secret(t, perchRef, "password"); got != "alfred-2" {
				t.Errorf("the delete removed another instance's record: %q", got)
			}
		})
	}
}

// removeRecord deletes the secret record under ref's field behind the
// registry's back, leaving a row whose ref points at nothing (a dangling ref).
func removeRecord(t *testing.T, e *env, ref integrations.Ref, field string) {
	t.Helper()
	ctx := context.Background()
	b := e.ks.NewBatch()
	defer func() { _ = b.Close() }()
	w := secrets.Write{Name: secrets.Name("integrations." + string(ref.Kind) + "." + string(ref.Instance) + "." + field), Delete: true, By: "test"}
	if err := e.secrets.Stage(ctx, b, w); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(ctx, storage.Sync); err != nil {
		t.Fatal(err)
	}
}

// Cell 24 (operator overlay, the production path): an
// integrations.<kind>.<id>.<field> operator value is a passthrough value that
// reaches the Registry as an overlay and never the secret store (config's
// OperatorSecrets feeds only owned keys; config's
// TestOperatorSecrets_IntegrationsValueIsPassthroughOnly pins that), so the
// stored record under the field stays a stored record (staleRecord) while the
// overlay supplies the served value. A manager's move is refused and so is a
// manager's delete; nothing is written or dialed.
func TestPut_MoveAndDeleteRefusedUnderIntegrationsOverlay(t *testing.T) {
	e := newEnv(t)
	r := e.registry(t, nil, nil)
	mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred("alfred-1"))
	if err := r.SetOverlay(context.Background(), overlay("integrations.notify.gcpd-roof.password", "env-pass")); err != nil {
		t.Fatal(err)
	}
	if by := current(t, r, signalRef).Locked["password"]; by == "" {
		t.Fatalf("the overlay did not lock the password field: %+v", current(t, r, signalRef).Locked)
	}
	before := snapshotOf(t, e)
	if _, err := r.Put(manager(), withURL(current(t, r, signalRef), "http://192.0.2.66/"), nil); !errors.Is(err, integrations.ErrForbidden) {
		t.Errorf("a manager's move under an operator value: err = %v, want ErrForbidden", err)
	}
	if err := r.Delete(manager(), signalRef); !errors.Is(err, integrations.ErrForbidden) {
		t.Errorf("a manager's delete under an operator value: err = %v, want ErrForbidden", err)
	}
	before.assertUntouched(t, e)
	if got := e.secret(t, signalRef, "password"); got != "alfred-1" {
		t.Errorf("the stored record = %q, want it kept", got)
	}
}

// Cell 24b (defensive): a store-level Ephemeral shadow on an integrations
// name is unreachable in production (only config's owned secret keys reach
// secrets.Store.Ephemeral, kernel/operator_secrets.go), but the move gate
// still counts a readable row's own ref without looking up the record, so a
// manager's move is refused here too. Only the move is asserted: the delete
// and create rules count stored records (staleRecord) and do not see the
// shadowed name.
func TestPut_MoveRefusedWhileStoreShadowsTheRecord(t *testing.T) {
	e := newEnv(t)
	r := e.registry(t, nil, nil)
	mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred("alfred-1"))
	e.secrets.Ephemeral("integrations.notify.gcpd-roof.password", secrets.NewValue("env-pass"), secrets.SourceEnv)
	before := snapshotOf(t, e)
	if _, err := r.Put(manager(), withURL(current(t, r, signalRef), "http://192.0.2.66/"), nil); !errors.Is(err, integrations.ErrForbidden) {
		t.Errorf("a manager's move while the store shadows the record: err = %v, want ErrForbidden", err)
	}
	before.assertUntouched(t, e)
}

// Cell 25 (a ref with no record): the move gate tests the row's ref alone, so
// a manager is refused even when the record under it is gone (a dangling
// ref), where nothing could be lost. While a record exists any gate stops the
// move away and back; this is the one case only the ref-alone form decides.
// An administrator's move over the same row is allowed and drops nothing, so
// it carries no secrets_dropped.
func TestPut_DanglingRefMoveRefusedForManagerAndNotADropForAdmin(t *testing.T) {
	setup := func(t *testing.T) (*env, *integrations.Registry) {
		t.Helper()
		e := newEnv(t)
		r := e.registry(t, nil, nil)
		mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred("alfred-1"))
		removeRecord(t, e, signalRef, "password")
		return e, e.registry(t, nil, nil)
	}
	t.Run("manager refused", func(t *testing.T) {
		e, r := setup(t)
		if _, ok := e.stored(t, signalRef); !ok {
			t.Fatal("no row")
		}
		before := snapshotOf(t, e)
		if _, err := r.Put(manager(), withURL(current(t, r, signalRef), "http://192.0.2.66/"), nil); !errors.Is(err, integrations.ErrForbidden) {
			t.Errorf("a manager's move over a dangling ref: err = %v, want ErrForbidden", err)
		}
		before.assertUntouched(t, e)
	})
	t.Run("admin move logs no drop", func(t *testing.T) {
		e, r := setup(t)
		mustPut(t, admin(), r, withURL(current(t, r, signalRef), "http://192.0.2.66/"), nil)
		if a := lastAction(t, e); a != "core.integration.change_url" {
			t.Errorf("audit = %q, want change_url with no secrets_dropped: no record was lost", a)
		}
	})
}

// Cell 26 (secrets_dropped means a record was lost): an administrator's move
// over a stored record removes it and says so; an administrator who clears
// the secret of a readable row over unchanged destinations removes it as the
// request's own act, which is not a drop. A clear carried by a move, or by a
// create over a leftover record, is still a drop: the move or the create is
// what removes the record.
func TestPut_SecretsDroppedOnlyWhenARecordIsRemoved(t *testing.T) {
	t.Run("move with a record", func(t *testing.T) {
		e := newEnv(t)
		r := e.registry(t, nil, nil)
		mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred("alfred-1"))
		mustPut(t, admin(), r, withURL(current(t, r, signalRef), "http://192.0.2.66/"), nil)
		if got := e.secret(t, signalRef, "password"); got != "" {
			t.Errorf("the move left the record (%d bytes)", len(got))
		}
		if a := lastAction(t, e); a != "core.integration.change_url secrets_dropped" {
			t.Errorf("audit = %q, want change_url secrets_dropped", a)
		}
	})
	t.Run("clear over unchanged destinations", func(t *testing.T) {
		e := newEnv(t)
		r := e.registry(t, nil, nil)
		mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred("alfred-1"))
		clear := current(t, r, signalRef)
		clear.Settings = map[string]any{"channel": "gcpd", "url": "http://192.0.2.20/", "password": nil}
		mustPut(t, admin(), r, clear, nil)
		if got := e.secret(t, signalRef, "password"); got != "" {
			t.Errorf("the clear left the record (%d bytes)", len(got))
		}
		if a := e.actions(t); !slices.Equal(a[len(a)-2:], []string{"core.integration.update", "core.integration.clear_secret"}) {
			t.Errorf("audit = %v, want update with no secrets_dropped and a clear_secret: the request cleared it itself", a)
		}
	})
	t.Run("clear carried by a create over a leftover record", func(t *testing.T) {
		e := newEnv(t)
		r := e.registry(t, nil, nil)
		leaveRecord(t, e, signalRef, "password", "alfred-1")
		create := signal("http://192.0.2.20/")
		create.Settings = map[string]any{"channel": "gcpd", "url": "http://192.0.2.20/", "password": nil}
		mustPut(t, admin(), r, create, nil)
		if got := e.secret(t, signalRef, "password"); got != "" {
			t.Errorf("the create left the record (%d bytes)", len(got))
		}
		if a := lastAction(t, e); a != "core.integration.create secrets_dropped" {
			t.Errorf("audit = %q, want create secrets_dropped: no row accounts for the record", a)
		}
	})
	t.Run("clear carried by a move", func(t *testing.T) {
		e := newEnv(t)
		r := e.registry(t, nil, nil)
		mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred("alfred-1"))
		move := current(t, r, signalRef)
		move.Settings = map[string]any{"channel": "gcpd", "url": "http://192.0.2.66/", "password": nil}
		mustPut(t, admin(), r, move, nil)
		if got := e.secret(t, signalRef, "password"); got != "" {
			t.Errorf("the move left the record (%d bytes)", len(got))
		}
		if a := lastAction(t, e); a != "core.integration.change_url secrets_dropped" {
			t.Errorf("audit = %q, want change_url secrets_dropped: the move removed the record", a)
		}
	})
}

// Cell 18 (R4, Local): Local needs secret rights, not core:admin alone: a
// custom-role core:admin and an admin-role API key are refused on Put and on
// Test, before anything is written or dialed; the interactive admin with the
// role is allowed (TestRegistry_LocalNeedsAdmin). Keeping a stored Local over
// unchanged destinations stays open to everyone, a custom admin included.
func TestPut_LocalRefusedWithoutSecretRights(t *testing.T) {
	for name, caller := range map[string]func() context.Context{"custom admin": customAdmin, "admin key": apiKey} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			r := e.registry(t, nil, nil)
			local := signal("http://192.0.2.20/")
			local.Local = true
			before := snapshotOf(t, e)
			if _, err := r.Put(caller(), local, nil); !errors.Is(err, integrations.ErrForbidden) {
				t.Fatalf("%s setting Local on Put: err = %v, want ErrForbidden", name, err)
			}
			if _, err := r.Test(caller(), local, nil); !errors.Is(err, integrations.ErrForbidden) {
				t.Errorf("%s setting Local on Test: err = %v, want ErrForbidden", name, err)
			}
			before.assertUntouched(t, e)
		})
	}

	e := newEnv(t)
	r := e.registry(t, nil, nil)
	local := signal("http://192.0.2.20/")
	local.Local = true
	mustPut(t, admin(), r, local, nil)
	keep := current(t, r, signalRef)
	keep.Name = "renamed by a custom admin"
	if got := mustPut(t, customAdmin(), r, keep, nil); !got.Local {
		t.Error("a custom admin could not keep Local over an unchanged destination")
	}
	if _, err := r.Put(customAdmin(), withURL(current(t, r, signalRef), "http://192.0.2.70/"), nil); !errors.Is(err, integrations.ErrForbidden) {
		t.Errorf("a custom admin keeping Local across a URL change: err = %v, want ErrForbidden", err)
	}
}

// Cell 19 (R4, operator-secret approval): a Put approves an operator-supplied
// secret onto the URL it stores (OperatorSecretOrigin) only with secret rights.
// A custom-role core:admin, an admin-role API key and a manager still write
// the URL, but the operator's secret does not follow it: it stays withheld and
// no request carries it. The interactive admin with the role approves it.
func TestOperatorSecret_ApprovalNeedsSecretRights(t *testing.T) {
	ctx := context.Background()
	pass := overlay("integrations.notify.gcpd-roof.password", "env-signal-pass")
	for _, tc := range []struct {
		name     string
		by       func() context.Context
		approved bool
	}{
		{"interactive admin with the role", admin, true},
		{"custom-role admin", customAdmin, false},
		{"admin-role API key", apiKey, false},
		{"manager", manager, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			r := e.registry(t, pass, nil)
			mustPut(t, tc.by(), r, signal("http://192.0.2.20/"), nil)
			row, _ := e.stored(t, signalRef)
			h, _ := r.Health(ctx, signalRef)
			sent := e.credentialsSentTo("http://192.0.2.20/")
			if tc.approved {
				if row.OperatorSecretOrigin["url"] != "http://192.0.2.20:80" || h.Status != integrations.HealthOK || !slices.Equal(sent, []string{"env-signal-pass"}) {
					t.Errorf("the admin's URL: OperatorSecretOrigin = %v, Health = %+v, sent %v", row.OperatorSecretOrigin, h, sent)
				}
				return
			}
			if len(row.OperatorSecretOrigin) != 0 || h.Status != integrations.HealthDegraded ||
				h.Message != integrations.ReasonOperatorSecretWithheld+": password" || slices.Contains(sent, "env-signal-pass") {
				t.Errorf("the %s's URL: OperatorSecretOrigin = %v, Health = %+v, sent %v", tc.name, row.OperatorSecretOrigin, h, sent)
			}
		})
	}
}

// owlcourt is a second notify adapter whose secret field has another name than
// the others', so a record written for one is not under the other's fields.
const owlcourt integrations.AdapterID = "hello.owlcourt"

type owlcourtSettings struct {
	URL   string      `json:"url,omitempty" schema:"format=uri"`
	Token secrets.Ref `json:"token,omitzero"`
}

// adapterRegistry is e.registry with one extra notify adapter, id, registered
// beside the shared test adapters. The adapter lives in test files only.
func adapterRegistry(t *testing.T, e *env, id integrations.AdapterID, display string, settings config.Schema) *integrations.Registry {
	t.Helper()
	r, err := integrations.New(e.options())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ds := append(e.descriptors(t), e.fake.Descriptor(integrations.Meta{
		ID: id, Kind: integrations.KindNotify, DisplayName: display, Settings: settings,
	}))
	if err := r.Register("hello", ds...); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := r.Load(context.Background(), nil); err != nil {
		t.Fatalf("Load: %v", err)
	}
	t.Cleanup(func() { _ = r.Close(context.Background()) })
	return r
}

// owlRegistry is e.registry with hello.owlcourt registered beside the
// shared test adapters.
func owlRegistry(t *testing.T, e *env) *integrations.Registry {
	t.Helper()
	return adapterRegistry(t, e, owlcourt, "Court of Owls", schema[owlcourtSettings](t))
}

// twinbats is a notify adapter with two secret fields, so a write can supply
// one while the other is stored.
const twinbats integrations.AdapterID = "hello.twinbats"

type twinbatsSettings struct {
	URL      string      `json:"url,omitempty" schema:"format=uri"`
	Password secrets.Ref `json:"password,omitzero"`
	Token    secrets.Ref `json:"token,omitzero"`
}

// twinRegistry is e.registry with hello.twinbats registered beside the shared
// test adapters.
func twinRegistry(t *testing.T, e *env) *integrations.Registry {
	t.Helper()
	return adapterRegistry(t, e, twinbats, "Twin Bats", schema[twinbatsSettings](t))
}

// triplebats is a notify adapter with three secret fields, so one write can
// supply one, clear one and leave the third stored.
const triplebats integrations.AdapterID = "hello.triplebats"

type triplebatsSettings struct {
	URL      string      `json:"url,omitempty" schema:"format=uri"`
	Password secrets.Ref `json:"password,omitzero"`
	Token    secrets.Ref `json:"token,omitzero"`
	Key      secrets.Ref `json:"key,omitzero"`
}

// tripleRegistry is e.registry with hello.triplebats registered beside the
// shared test adapters.
func tripleRegistry(t *testing.T, e *env) *integrations.Registry {
	t.Helper()
	return adapterRegistry(t, e, triplebats, "Triple Bats", schema[triplebatsSettings](t))
}

// Cell 27 (a supplied secret drops the withheld ones): while an operator
// value moves the URL, the stored secrets are withheld but kept. An
// administrator who supplies one of two secrets over those unchanged
// effective destinations stores the new one for the operator's destination,
// and the other, withheld for a different destination, cannot stay beside it:
// it is removed, and the audit record says it dropped a secret.
func TestPut_SuppliedSecretDropsWithheldSibling(t *testing.T) {
	e := newEnv(t)
	r := twinRegistry(t, e)
	twin := integrations.InstanceConfig{
		Ref: signalRef, Adapter: twinbats, Name: "Twin Bats", Enabled: true,
		Settings: map[string]any{"url": "http://192.0.2.20/"},
	}
	both := map[string]secrets.Value{"password": secrets.NewValue("alfred-1"), "token": secrets.NewValue("lucius-1")}
	mustPut(t, admin(), r, twin, both)
	if e.secret(t, signalRef, "token") != "lucius-1" {
		t.Fatal("the token was not stored")
	}
	if err := r.SetOverlay(context.Background(), overlay("integrations.notify.gcpd-roof.url", "http://192.0.2.99/")); err != nil {
		t.Fatal(err)
	}
	mustPut(t, admin(), r, current(t, r, signalRef), cred("alfred-2"))
	if got := e.secret(t, signalRef, "password"); got != "alfred-2" {
		t.Errorf("the supplied password = %q, want alfred-2", got)
	}
	if got := e.secret(t, signalRef, "token"); got != "" {
		t.Errorf("the withheld token survived beside the new secret (%d bytes)", len(got))
	}
	if !slices.Contains(e.actions(t), "core.integration.update secrets_dropped") {
		t.Errorf("audit = %v, want an update recording the dropped token", e.actions(t))
	}
}

// auditRecords are the committed audit records whose action is action,
// newest first.
func auditRecords(t *testing.T, e *env, action string) []audit.Record {
	t.Helper()
	var out []audit.Record
	for rec, err := range e.audit.Query(context.Background(), audit.Filter{Limit: audit.MaxQueryLimit}) {
		if err != nil {
			t.Fatalf("query audit: %v", err)
		}
		if rec.Action == action {
			out = append(out, rec)
		}
	}
	return out
}

// allAuditJSON is every committed audit record, encoded, for a search for a
// value that must not be in any of them.
func allAuditJSON(t *testing.T, e *env) string {
	t.Helper()
	var all []audit.Record
	for rec, err := range e.audit.Query(context.Background(), audit.Filter{Limit: audit.MaxQueryLimit}) {
		if err != nil {
			t.Fatalf("query audit: %v", err)
		}
		all = append(all, rec)
	}
	raw, err := json.Marshal(all)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// Cell 28 (a deliberate clear is audited): an administrator who clears the
// secret of a readable row over unchanged destinations removes the record as
// the request's own act, not as a drop. The update record says nothing of it,
// so the clear has its own record, core.integration.clear_secret, naming the
// adapter, instance and field. No value, and nothing derived from one, is in
// any audit record. A ref with no record under it, an absent ref, a refused
// clear and a clear carried by a repair of a malformed row (which drops the
// records under the instance and says so in the update's Reason) record no
// clear_secret, and a request that clears several fields records one for each.
func TestPut_ClearSecretIsAudited(t *testing.T) {
	const marker = "alfred-marker-7f3"
	clearBody := func(t *testing.T, r *integrations.Registry) integrations.InstanceConfig {
		c := current(t, r, signalRef)
		c.Settings = map[string]any{"channel": "gcpd", "url": "http://192.0.2.20/", "password": nil}
		return c
	}
	t.Run("admin clear with a record", func(t *testing.T) {
		e := newEnv(t)
		r := e.registry(t, nil, nil)
		mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred(marker))
		mustPut(t, admin(), r, clearBody(t, r), nil)
		if got := e.secret(t, signalRef, "password"); got != "" {
			t.Fatalf("the clear left the record (%d bytes)", len(got))
		}
		recs := auditRecords(t, e, "core.integration.clear_secret")
		if len(recs) != 1 {
			t.Fatalf("clear_secret records = %d, want 1: %v", len(recs), e.actions(t))
		}
		d := recs[0].Details
		if d["field"] != "password" || d["instance"] != signalRef.String() || d["adapter"] != string(batsignal) {
			t.Errorf("clear_secret details = %v, want the adapter, instance and field", d)
		}
		if upd := auditRecords(t, e, "core.integration.update"); len(upd) != 1 || upd[0].Reason != "" {
			t.Errorf("the update record = %+v, want one with no Reason beside the clear_secret", upd)
		}
		if strings.Contains(allAuditJSON(t, e), marker) {
			t.Error("the secret's value is in an audit record")
		}
	})
	t.Run("a ref with no record", func(t *testing.T) {
		e := newEnv(t)
		r := e.registry(t, nil, nil)
		mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred(marker))
		removeRecord(t, e, signalRef, "password")
		r = e.registry(t, nil, nil)
		mustPut(t, admin(), r, clearBody(t, r), nil)
		if n := len(auditRecords(t, e, "core.integration.clear_secret")); n != 0 {
			t.Errorf("clear_secret records = %d, want 0: no record was removed", n)
		}
	})
	t.Run("an absent ref", func(t *testing.T) {
		e := newEnv(t)
		r := e.registry(t, nil, nil)
		mustPut(t, admin(), r, signal("http://192.0.2.20/"), nil)
		mustPut(t, admin(), r, clearBody(t, r), nil)
		if n := len(auditRecords(t, e, "core.integration.clear_secret")); n != 0 {
			t.Errorf("clear_secret records = %d, want 0: there was no secret", n)
		}
	})
	t.Run("refused clear", func(t *testing.T) {
		e := newEnv(t)
		r := e.registry(t, nil, nil)
		mustPut(t, admin(), r, signal("http://192.0.2.20/"), cred(marker))
		before := snapshotOf(t, e)
		if _, err := r.Put(manager(), clearBody(t, r), nil); !errors.Is(err, integrations.ErrForbidden) {
			t.Fatalf("a manager's clear: err = %v, want ErrForbidden", err)
		}
		before.assertUntouched(t, e)
		if n := len(auditRecords(t, e, "core.integration.clear_secret")); n != 0 {
			t.Errorf("clear_secret records = %d after a refused clear", n)
		}
	})
	t.Run("two fields, both cleared", func(t *testing.T) {
		e := newEnv(t)
		r := twinRegistry(t, e)
		twin := integrations.InstanceConfig{Ref: signalRef, Adapter: twinbats, Name: "Twin Bats", Enabled: true,
			Settings: map[string]any{"url": "http://192.0.2.20/"}}
		mustPut(t, admin(), r, twin, map[string]secrets.Value{"password": secrets.NewValue("alfred-1"), "token": secrets.NewValue("lucius-1")})
		c := current(t, r, signalRef)
		c.Settings = map[string]any{"url": "http://192.0.2.20/", "password": nil, "token": nil}
		mustPut(t, admin(), r, c, nil)
		var fields []string
		for _, rec := range auditRecords(t, e, "core.integration.clear_secret") {
			fields = append(fields, rec.Details["field"].(string))
		}
		slices.Sort(fields)
		if !slices.Equal(fields, []string{"password", "token"}) {
			t.Errorf("clear_secret fields = %v, want one record per cleared field: [password token]", fields)
		}
	})
	t.Run("a clear carried by the repair of a malformed row", func(t *testing.T) {
		e := newEnv(t)
		mustPut(t, admin(), e.registry(t, nil, nil), signal("http://192.0.2.20/"), cred(marker))
		malformRow(t, e)
		r := e.registry(t, nil, nil)
		repair := signal("http://192.0.2.20/")
		repair.Version = 7
		repair.Settings["password"] = nil
		mustPut(t, admin(), r, repair, nil)
		if got := e.secret(t, signalRef, "password"); got != "" {
			t.Fatalf("the repair left the record (%d bytes)", len(got))
		}
		if a := lastAction(t, e); a != "core.integration.update secrets_dropped" {
			t.Errorf("audit = %q, want the repair recording the removed record as a drop", a)
		}
		if n := len(auditRecords(t, e, "core.integration.clear_secret")); n != 0 {
			t.Errorf("clear_secret records = %d, want 0: a repair has no row to clear a field of", n)
		}
	})
}

// Cell 29 (a clear beside a drop): an operator value moves the URL while the
// row, unchanged, holds three secrets. One request supplies the password,
// clears the token and says nothing of the key. The token is the request's own
// clear, so it has a clear_secret record; the key is withheld for the
// operator's destination and cannot stay beside the new password, so it is
// dropped, and the update's Reason says so. The key is not recorded as a
// clear: a clear anywhere in the request does not make every removal one.
func TestPut_ClearBesideDropRecordsOnlyTheClear(t *testing.T) {
	e := newEnv(t)
	r := tripleRegistry(t, e)
	triple := integrations.InstanceConfig{Ref: signalRef, Adapter: triplebats, Name: "Triple Bats", Enabled: true,
		Settings: map[string]any{"url": "http://192.0.2.20/"}}
	mustPut(t, admin(), r, triple, map[string]secrets.Value{
		"password": secrets.NewValue("alfred-1"), "token": secrets.NewValue("lucius-1"), "key": secrets.NewValue("selina-1"),
	})
	if err := r.SetOverlay(context.Background(), overlay("integrations.notify.gcpd-roof.url", "http://192.0.2.99/")); err != nil {
		t.Fatal(err)
	}
	c := current(t, r, signalRef)
	c.Settings["token"] = nil
	mustPut(t, admin(), r, c, cred("alfred-2"))
	if got := e.secret(t, signalRef, "password"); got != "alfred-2" {
		t.Errorf("the supplied password = %q, want alfred-2", got)
	}
	for _, f := range []string{"token", "key"} {
		if got := e.secret(t, signalRef, f); got != "" {
			t.Errorf("the %s record survived (%d bytes)", f, len(got))
		}
	}
	var fields []string
	for _, rec := range auditRecords(t, e, "core.integration.clear_secret") {
		fields = append(fields, rec.Details["field"].(string))
	}
	if !slices.Equal(fields, []string{"token"}) {
		t.Errorf("clear_secret fields = %v, want only the field the request cleared: [token]", fields)
	}
	if upd := auditRecords(t, e, "core.integration.update"); len(upd) == 0 || upd[0].Reason != "secrets_dropped" {
		t.Errorf("update records = %+v, want the newest to record the dropped key as secrets_dropped", upd)
	}
}
