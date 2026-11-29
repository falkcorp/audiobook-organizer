// file: internal/books/appconfig/fold_secret_ref_test.go
// version: 1.0.0
// guid: 6f2d8b14-c5a9-4e37-90b1-7d3e0a4c8f56
// last-edited: 2026-11-29

package appconfig

import (
	"errors"
	"testing"

	coreconfig "github.com/falkcorp/mediacore/config"
)

// refLessProvider is a provider entry with no reference to its client secret: the
// shape the fold gives a new entry, and what a list written without the field
// holds. Whether the secret exists is the lookup's answer.
const refLessProvider = `[{"id":"github","kind":"github","client_id":"a","default_role":"viewer"}]`

// refLessWorld is an Engine over a provider list whose one entry has no secret
// reference, the provider list owner-protected, and the secret in the state given.
func refLessWorld(t *testing.T, state string) (*Engine, *fakeAccess) {
	t.Helper()
	e, f := foldEngine(t, refLessProvider)
	f.ownerOnly = map[coreconfig.Path]bool{oidcProvidersKey: true}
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

// TestFold_AnEntryWithoutASecretReferenceGainsOneWhenTheSecretMightBeSet: a save
// that resends an oauth_* field of an entry that has no reference to its client
// secret merges to a list that adds the reference whenever the secret might be
// set, the same fail-closed reading a clear uses (secretMayBeSet): a stored
// secret, and one whose lookup failed (an unreadable record, a store error).
// That is a change of the owner-protected list, so the caller who is not the
// owner is refused with nothing written, and the owner's save writes the entry
// with its reference. A secret the lookup says is not set adds nothing: the list
// is the one in force, no write is made, and anyone's save passes.
//
// The refusal for a failed lookup is the consequence of treating an unknown
// secret as set. Before this cell the entry was left without a reference in that
// case and the non-owner's save went through.
func TestFold_AnEntryWithoutASecretReferenceGainsOneWhenTheSecretMightBeSet(t *testing.T) {
	resend := set("oauth_github_client_id", `"a"`)
	for _, c := range []struct {
		state    string
		mightSet bool
	}{
		{"stored", true},
		{"unreadable", true},
		{"lookup error", true},
		{"not set", false},
	} {
		t.Run(c.state+"/not the owner", func(t *testing.T) {
			e, f := refLessWorld(t, c.state)
			_, err := e.Update(t.Context(), notOwner, resend)
			if !c.mightSet {
				if err != nil || len(f.applied) != 0 {
					t.Fatalf("a secret that is not set: err=%v applied=%v", err, f.applied)
				}
				return
			}
			var prot *coreconfig.ProtectedError
			if !errors.As(err, &prot) {
				t.Fatalf("a caller who is not the owner rewrote the provider list (%s): err=%v", c.state, err)
			}
			if len(f.applied) != 0 {
				t.Fatalf("a refused save applied %v", f.applied)
			}
		})
		t.Run(c.state+"/owner", func(t *testing.T) {
			e, f := refLessWorld(t, c.state)
			// A store that keeps failing its reads also fails the re-projection
			// that follows the commit: the write itself has happened.
			if _, err := e.Update(t.Context(), adminActor, resend); err != nil && c.state != "lookup error" {
				t.Fatalf("the owner's save (%s): %v", c.state, err)
			}
			wrote := len(f.applied) == 1 && string(f.vals[oidcProvidersKey]) != refLessProvider
			if wrote != c.mightSet {
				t.Fatalf("%s: the owner's save wrote the list=%v, want %v (list %s)", c.state, wrote, c.mightSet, f.vals[oidcProvidersKey])
			}
		})
	}
}
