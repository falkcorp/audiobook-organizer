// file: internal/books/appconfig/undo_unowned_test.go
// version: 1.0.0
// guid: 3e7a91c4-6d02-4b58-9f13-a0c8d5e72b64
// last-edited: 2026-11-29

package appconfig

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	coreconfig "github.com/falkcorp/mediacore/config"
)

// ownerClearRig is ownerRig plus a residual store, with owner_email owner-only
// the way core reports it: while no owner is set core refuses an owner-only key
// to every caller (Options.OwnerKeysOperatorOnlyUntilOwnerSet).
func ownerClearRig(t *testing.T) (*Engine, *fakeAccess, *fakeResidual) {
	return ownerClearRigFor(t, "alfred@wayne.example")
}

// ownerClearRigFor is ownerClearRig with owner as the configured owner ("" for none).
func ownerClearRigFor(t *testing.T, owner string) (*Engine, *fakeAccess, *fakeResidual) {
	t.Helper()
	f := newFake()
	f.vals["core.log.level"] = json.RawMessage(`"warn"`)
	f.vals[ownerKey] = mustMarshal(owner)
	f.vals["modules.books.identity.cf_access_team_domain"] = json.RawMessage(`"arkham"`)
	f.vals["modules.books.identity.cf_access_aud"] = json.RawMessage(`"gotham-aud"`)
	f.vals["modules.books.cfaccess.allowed_emails"] = json.RawMessage(`""`)
	f.vals["core.auth.mode"] = mustMarshal("required")
	f.vals[oidcProvidersKey] = json.RawMessage(`[]`)
	f.defs[ownerKey] = json.RawMessage(`""`)
	f.ownerOnly = map[coreconfig.Path]bool{ownerKey: true}
	f.ownerKey = ownerKey
	res := newFakeResidual()
	e := New(f, nil, WithResidual(res))
	if err := e.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return e, f, res
}

// TestUpdate_ClearingTheOwnerWithALaterWriteIsRefusedBeforeAnyWrite: a save that
// clears owner_email (empties it, blanks it, sends null or unsets it) and also
// puts or clears a secret or writes a residual setting is refused with a field
// error that says to clear the owner in a save of its own. Nothing is written,
// not one core Apply, secret put or delete, or residual save, and the owner is
// the one it was. The failure injection is off: the refusal does not depend on a
// later step failing, which is what made the combination unrecoverable (once
// core's keys commit the clear, no owner is set and core refuses the undo).
func TestUpdate_ClearingTheOwnerWithALaterWriteIsRefusedBeforeAnyWrite(t *testing.T) {
	clears := map[string]func(u *config.Update){
		"empty": func(u *config.Update) { u.Set["owner_email"] = json.RawMessage(`""`) },
		"blank": func(u *config.Update) { u.Set["owner_email"] = json.RawMessage(`"   "`) },
		"null":  func(u *config.Update) { u.Set["owner_email"] = json.RawMessage(`null`) },
		"unset": func(u *config.Update) { u.Unset = append(u.Unset, "owner_email") },
		"empty+more": func(u *config.Update) {
			u.Set["owner_email"] = json.RawMessage(`""`)
			u.Set["log_level"] = json.RawMessage(`"debug"`)
		},
	}
	others := map[string]func(u *config.Update){
		"secret put":     func(u *config.Update) { u.Set["openai_api_key"] = json.RawMessage(`"harley"`) },
		"secret clear":   func(u *config.Update) { u.Set["openai_api_key"] = json.RawMessage(`""`) },
		"secret unset":   func(u *config.Update) { u.Unset = append(u.Unset, "openai_api_key") },
		"residual set":   func(u *config.Update) { u.Set["protected_paths"] = json.RawMessage(`["/vault"]`) },
		"residual unset": func(u *config.Update) { u.Unset = append(u.Unset, "protected_paths") },
	}
	for cn, clear := range clears {
		for on, other := range others {
			t.Run(cn+"/"+on, func(t *testing.T) {
				e, f, res := ownerClearRig(t)
				u := config.Update{Set: map[string]json.RawMessage{}}
				clear(&u)
				other(&u)
				gen := e.Generation()
				_, err := e.Update(t.Context(), adminActor, u)
				if !errors.Is(err, coreconfig.ErrInvalid) || !strings.Contains(err.Error(), ownerClearAloneMessage) || !strings.Contains(err.Error(), "owner_email") {
					t.Fatalf("want an invalid-field refusal saying %q for owner_email, got %v", ownerClearAloneMessage, err)
				}
				if len(f.applied) != 0 || len(f.puts) != 0 || len(f.dels) != 0 || len(f.trace) != 0 || res.saves != 0 || e.Generation() != gen {
					t.Fatalf("a refused save wrote: applied=%d puts=%v dels=%v trace=%v saves=%d", len(f.applied), f.puts, f.dels, f.trace, res.saves)
				}
				if got := string(f.vals[ownerKey]); got != `"alfred@wayne.example"` || e.Snapshot().OwnerEmail != "alfred@wayne.example" {
					t.Fatalf("the owner changed: %s / %q", got, e.Snapshot().OwnerEmail)
				}
			})
		}
	}
}

// TestUpdate_ClearingTheOwnerAloneStillWorksForTheOwner: the refusal above is
// for the combination only. The owner's save that clears owner_email commits in
// one core batch, alone or beside other core keys (the whole batch is one
// Apply), whichever way the clear is spelled, and leaves no secret or residual
// write to fail afterwards.
func TestUpdate_ClearingTheOwnerAloneStillWorksForTheOwner(t *testing.T) {
	cases := map[string]config.Update{
		"empty":                   set("owner_email", `""`),
		"blank":                   set("owner_email", `"  "`),
		"unset":                   {Unset: []string{"owner_email"}},
		"beside another core key": set("owner_email", `""`, "log_level", `"debug"`),
	}
	for name, u := range cases {
		t.Run(name, func(t *testing.T) {
			e, f, res := ownerClearRig(t)
			if _, err := e.Update(t.Context(), adminActor, u); err != nil {
				t.Fatalf("the owner's clear: %v", err)
			}
			if len(f.applied) != 1 || len(f.puts) != 0 || len(f.dels) != 0 || res.saves != 0 {
				t.Fatalf("want exactly one core batch: applied=%d puts=%v dels=%v saves=%d", len(f.applied), f.puts, f.dels, res.saves)
			}
			if got := e.Snapshot().OwnerEmail; strings.TrimSpace(got) != "" {
				t.Fatalf("the owner was not cleared: %q", got)
			}
		})
	}
}

// TestUpdate_ResendingAnEmptyOwnerWhileNoOwnerIsSetIsNotARefusal: the refusal is
// for clearing an owner that is set. With none set, a whole-form save resends
// owner_email empty beside other writes and changes nothing about it, so the
// save goes through: the secret is stored, the residual setting is saved, and
// owner_email is left as it is.
func TestUpdate_ResendingAnEmptyOwnerWhileNoOwnerIsSetIsNotARefusal(t *testing.T) {
	for name, other := range map[string][2]string{
		"secret put":   {"openai_api_key", `"harley"`},
		"residual set": {"protected_paths", `["/vault"]`},
	} {
		t.Run(name, func(t *testing.T) {
			e, f, res := ownerClearRigFor(t, "")
			if _, err := e.Update(t.Context(), adminActor, set("owner_email", `""`, other[0], other[1])); err != nil {
				t.Fatalf("a form save resending an empty owner while none is set: %v", err)
			}
			if len(f.puts)+res.saves != 1 {
				t.Fatalf("the other write did not happen: puts=%v saves=%d", f.puts, res.saves)
			}
			if got := string(f.vals[ownerKey]); got != `""` {
				t.Fatalf("owner_email changed: %s", got)
			}
		})
	}
}
