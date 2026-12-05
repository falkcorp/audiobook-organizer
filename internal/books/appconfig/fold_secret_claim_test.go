// file: internal/books/appconfig/fold_secret_claim_test.go
// version: 1.0.0
// guid: 3d8b5f20-7a4e-4c19-8e62-0b9f1c7d4a35
// last-edited: 2026-11-29

package appconfig

import (
	"errors"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/secrets"
)

const ghSecret = secrets.Name("core.auth.oidc.github.client_secret")

// secretClaimWorld is an Engine whose provider list is owner-only (the store
// refuses a write of it to a caller who is not the owner) and holds one provider
// with a stored client secret. state shapes what the secret lookup answers.
func secretClaimWorld(t *testing.T, registered bool, state string) (*Engine, *fakeAccess) {
	t.Helper()
	e, f := foldEngine(t, `[{"id":"github","kind":"github","client_id":"a","default_role":"viewer","client_secret":{"secret":"core.auth.oidc.github.client_secret"}}]`)
	// The provider's client secret is owner-only in core too (core.auth.oidc.<id>.client_secret,
	// ProtectOwner), and core judges that before it looks at whether anything changes.
	f.ownerOnly = map[coreconfig.Path]bool{oidcProvidersKey: true, coreconfig.Path(ghSecret): true}
	if !registered {
		delete(f.regSecret, coreconfig.Path(ghSecret))
	}
	switch state {
	case "stored":
		f.secrets[ghSecret] = "gotham-synthetic-secret"
	case "unreadable":
		f.secrets[ghSecret] = "gotham-synthetic-secret"
		f.unreadble[ghSecret] = true
	case "lookup error":
		f.secrets[ghSecret] = "gotham-synthetic-secret"
		f.secretErr[ghSecret] = errors.New("secret store: read failed")
	case "not set":
	default:
		t.Fatalf("unknown state %q", state)
	}
	return e, f
}

var notOwner = config.Actor{Subject: "user:harley", Interactive: true, Owner: false, Can: func(string) bool { return true }}

// TestFold_ClearingAClientSecretAsksForTheOwnerWhenItMightBeSet: clearing a
// provider's client secret is a write of the owner-protected provider list. A
// lookup that fails (an unreadable record, a store error) leaves it unknown
// whether the secret is set, and an unknown secret is treated as set: the
// caller who is not the owner is refused with nothing cleared, and the owner's
// clear goes through (how an unreadable secret is removed). A secret that the
// lookup says is not set is nothing to clear and asks for no one.
func TestFold_ClearingAClientSecretAsksForTheOwnerWhenItMightBeSet(t *testing.T) {
	clear := set("oauth_github_client_secret", `""`)
	for _, registered := range []bool{true, false} {
		for _, state := range []string{"stored", "unreadable", "lookup error"} {
			name := state + "/unregistered"
			if registered {
				name = state + "/registered"
			}
			t.Run(name+"/not the owner is refused", func(t *testing.T) {
				e, f := secretClaimWorld(t, registered, state)
				_, err := e.Update(t.Context(), notOwner, clear)
				var prot *coreconfig.ProtectedError
				if !errors.As(err, &prot) {
					t.Fatalf("a caller who is not the owner cleared the client secret (%s): err=%v", state, err)
				}
				if _, still := f.secrets[ghSecret]; !still || len(f.dels) != 0 {
					t.Fatalf("a refused clear removed the secret: secrets=%v dels=%v", f.secrets, f.dels)
				}
			})
			t.Run(name+"/owner clears", func(t *testing.T) {
				e, f := secretClaimWorld(t, registered, state)
				_, err := e.Update(t.Context(), adminActor, clear)
				// A store that keeps failing its reads also fails the re-projection
				// that follows the commit: the clear itself has happened.
				if err != nil && (state != "lookup error" || !strings.Contains(err.Error(), "re-projecting")) {
					t.Fatalf("the owner's clear (%s): %v", state, err)
				}
				if _, still := f.secrets[ghSecret]; still {
					t.Fatalf("the owner's clear left the secret (%s)", state)
				}
			})
		}
		t.Run("not set/"+map[bool]string{true: "registered", false: "unregistered"}[registered]+"/asks for no one", func(t *testing.T) {
			e, f := secretClaimWorld(t, registered, "not set")
			list := string(f.vals[oidcProvidersKey])
			if _, err := e.Update(t.Context(), notOwner, clear); err != nil {
				t.Fatalf("clearing a secret that is not set was refused: %v", err)
			}
			// Nothing was set, so nothing may have been stored, and the owner-
			// protected list is as it was.
			if len(f.secrets) != 0 || len(f.puts) != 0 || string(f.vals[oidcProvidersKey]) != list {
				t.Fatalf("a clear of a secret that is not set changed the store: secrets=%v puts=%v list=%s", f.secrets, f.puts, f.vals[oidcProvidersKey])
			}
			// A registered key's clear is an Unset (no secret-store call at all);
			// an unregistered one still asks the store to delete the secret that is
			// not there (a no-op, but a call: see todo.d). Either way, only that name.
			for _, n := range f.dels {
				if registered || n != ghSecret {
					t.Fatalf("unexpected secret deletion: %v", f.dels)
				}
			}
		})
	}
}
