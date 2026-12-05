// file: internal/books/appconfig/write_drop_unchanged_test.go
// version: 1.0.0
// guid: 8c1e5a47-2f93-4b60-a7d8-3e9b0c4f6d12
// last-edited: 2026-11-29

package appconfig

import (
	"errors"
	"testing"

	coreconfig "github.com/falkcorp/mediacore/config"
)

const (
	audKey      = "modules.books.identity.cf_access_aud"
	teamKey     = "modules.books.identity.cf_access_team_domain"
	allowedKey  = "modules.books.cfaccess.allowed_emails"
	authModeKey = "core.auth.mode"
	logLevelKey = "core.log.level"
)

// ownerOnlyRig is ownerRig with an owner, the way core would guard it: the owner
// trust-root keys refuse a caller who is not the owner (Apply) and report
// ProtectOwner (Lookup), and core.auth.mode is the fail-closed one.
func ownerOnlyRig(t *testing.T) (*Engine, *fakeAccess) {
	t.Helper()
	e, f := ownerRig(t, "alfred@wayne.example")
	f.ownerOnly = map[coreconfig.Path]bool{
		ownerKey: true, teamKey: true, audKey: true, allowedKey: true, authModeKey: true,
	}
	f.failClosed = map[coreconfig.Path]bool{authModeKey: true}
	return e, f
}

// TestDropUnchanged_AWholeFormSaveOfUnchangedOwnerKeysIsNotRefused: a caller who
// is not the owner saves the whole form: every owner-only key it holds goes back
// with the value in force, beside one ordinary key whose value changed. The
// owner-only keys are dropped from the patch, so core is never asked for the
// owner and the ordinary key lands alone. With the drop gone, core refuses the
// owner-only keys and the ordinary change goes with them.
func TestDropUnchanged_AWholeFormSaveOfUnchangedOwnerKeysIsNotRefused(t *testing.T) {
	e, f := ownerOnlyRig(t)
	save := set(
		"owner_email", `"alfred@wayne.example"`,
		"cf_access_team_domain", `"arkham"`,
		"cf_access_aud", `"gotham-aud"`,
		"oauth_allowed_emails", `""`,
		"log_level", `"debug"`,
	)
	if _, err := e.Update(t.Context(), plainAdmin, save); err != nil {
		t.Fatalf("a whole-form save with unchanged owner-only keys was refused: %v", err)
	}
	if len(f.applied) != 1 {
		t.Fatalf("want one Apply, got %d", len(f.applied))
	}
	if got := f.applied[0].Set; len(got) != 1 || string(got[logLevelKey]) != `"debug"` {
		t.Fatalf("the patch holds more than the ordinary key: %v", got)
	}
}

// TestDropUnchanged_ANoOpSaveWritesNothing: the same whole-form save with no
// ordinary change reaches core with an empty patch, so no Apply runs at all and
// the generation does not move.
func TestDropUnchanged_ANoOpSaveWritesNothing(t *testing.T) {
	e, f := ownerOnlyRig(t)
	gen := f.Generation()
	if _, err := e.Update(t.Context(), plainAdmin, set("owner_email", `"alfred@wayne.example"`, "cf_access_aud", `"gotham-aud"`)); err != nil {
		t.Fatalf("an unchanged resend was refused: %v", err)
	}
	if len(f.applied) != 0 || f.Generation() != gen {
		t.Fatalf("an unchanged resend wrote: applied=%v generation %d -> %d", f.applied, gen, f.Generation())
	}
}

// TestDropUnchanged_AChangedOwnerKeyRefusesTheWholeSave: one owner-only key
// changed in an otherwise unchanged whole-form save refuses it all; the ordinary
// key beside it does not land either, and nothing is applied.
func TestDropUnchanged_AChangedOwnerKeyRefusesTheWholeSave(t *testing.T) {
	e, f := ownerOnlyRig(t)
	gen := f.Generation()
	_, err := e.Update(t.Context(), plainAdmin, set(
		"cf_access_team_domain", `"arkham"`,
		"cf_access_aud", `"batcave"`,
		"log_level", `"debug"`,
	))
	if !errors.Is(err, coreconfig.ErrForbidden) {
		t.Fatalf("a changed owner-only key from a caller who is not the owner: %v", err)
	}
	if len(f.applied) != 0 || f.Generation() != gen || string(f.vals[logLevelKey]) != `"warn"` {
		t.Fatalf("a refused save wrote: applied=%v generation %d -> %d log_level=%s", f.applied, gen, f.Generation(), f.vals[logLevelKey])
	}
}

// TestDropUnchanged_KeepsAKeyThatCoreWeighsOnItsOwnRules: a key whose state is
// something other than "free" is never dropped, however equal its value: core
// decides it. Pending (a change waiting on a restart), locked (an operator layer
// forces it), quarantined (its stored row is ignored) and fail-closed (the stored
// row is what the rule weighs; the owner's own resend must store it) each reach
// core, which refuses a caller who is not the owner. The free key beside them is
// the control: dropped, so its resend passes.
func TestDropUnchanged_KeepsAKeyThatCoreWeighsOnItsOwnRules(t *testing.T) {
	for _, c := range []struct {
		name  string
		head  string
		value string
		arm   func(*fakeAccess)
		kept  bool
	}{
		{"free (control)", "cf_access_aud", `"gotham-aud"`, func(*fakeAccess) {}, false},
		{"pending", "cf_access_aud", `"gotham-aud"`, func(f *fakeAccess) { f.pending = map[coreconfig.Path]bool{audKey: true} }, true},
		{"locked by an operator layer", "cf_access_team_domain", `"arkham"`, func(f *fakeAccess) { f.locked[teamKey] = "env ABO_BOOKS_IDENTITY_CF_ACCESS_TEAM_DOMAIN" }, true},
		{"quarantined", "cf_access_aud", `"gotham-aud"`, func(f *fakeAccess) {
			f.quarantined = map[coreconfig.Path]error{audKey: errors.New("the stored row did not validate")}
		}, true},
		{"fail-closed (not locked, not pending)", "enable_auth", `true`, func(*fakeAccess) {}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, f := ownerOnlyRig(t)
			c.arm(f)
			_, err := e.Update(t.Context(), plainAdmin, set(c.head, c.value))
			var prot *coreconfig.ProtectedError
			if c.kept {
				if !errors.As(err, &prot) || prot.Path != coreconfig.Path(c.head) {
					t.Fatalf("%s: the key never reached core's owner check: %v", c.name, err)
				}
				if len(f.applied) != 0 {
					t.Fatalf("%s: a refused save applied %v", c.name, f.applied)
				}
				return
			}
			if err != nil || len(f.applied) != 0 {
				t.Fatalf("%s: an unchanged resend of a free owner-only key: err=%v applied=%v", c.name, err, f.applied)
			}
		})
	}
}
