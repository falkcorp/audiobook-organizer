// file: core/kernel/oidc_client_secret_owner_test.go
// version: 1.0.0
// guid: 6c1e4b97-2d85-4f03-a9b6-e7d0c3a15f48
// last-edited: 2026-11-29

package kernel

import (
	"context"
	"errors"
	"testing"

	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/secrets"
)

// TestCoreSections_OIDCClientSecretIsOwnerOnly (05-authn §8, 05-config §1.3.7's
// owner trust-root row): a provider entry's client secret is ProtectOwner, set
// and clear alike, through the same Apply every route uses.
//
//   - Once an owner is set: an interactive admin who is not the owner, and a
//     key-style actor with every permission, are refused for the set and for the
//     clear, and the owner succeeds at both.
//   - While no owner is set (the operator-only rule): every caller is refused,
//     the owner's own actor included.
//
// A refusal commits nothing: no commit, and the secret is as it was.
func TestCoreSections_OIDCClientSecretIsOwnerOnly(t *testing.T) {
	owned := true
	in := configIn(t)
	in.OwnerSet = func() bool { return owned }
	in.OwnerKeysOperatorOnlyUntilOwnerSet = true
	cb, cm := startedCfg(t, in)

	owner := interactiveAdmin()
	owner.Owner = true
	admin := interactiveAdmin()
	key := config.Actor{Subject: "key:lucius", Can: func(string) bool { return true }}
	const github = config.Path("core.auth.oidc.github.client_secret")
	entry := `[{"id":"github","kind":"github","issuer":"","client_id":"bat","scopes":[],"allowed_emails":["bruce@example.com"],"allowed_domains":[],"default_role":"viewer","link_existing_by_email":true}]`
	if err := applyOne(cb, owner, "core.auth.oidc.providers", entry); err != nil {
		t.Fatal(err)
	}
	clear := func(a config.Actor) error {
		_, err := cb.store.Apply(context.Background(), config.Patch{Unset: []config.Path{github}}, a)
		return err
	}
	secretSet := func() bool {
		ks, ok := cb.store.Lookup(github)
		return ok && ks.Secret != nil && ks.Secret.Set
	}
	refused := func(what string, err error, operatorOnly bool) {
		t.Helper()
		var pe *config.ProtectedError
		if !errors.As(err, &pe) || !errors.Is(err, config.ErrProtected) || pe.Need != config.ProtectOwner || pe.Path != github || pe.OperatorOnly != operatorOnly {
			t.Errorf("%s: %v, want a ProtectOwner refusal of %s (operator-only %v)", what, err, github, operatorOnly)
		}
	}
	untouched := func(what string, commits int, want bool) {
		t.Helper()
		if len(cm.Commits()) != commits || secretSet() != want {
			t.Errorf("%s: commits %d -> %d, secret set %v, want no commit and set=%v", what, commits, len(cm.Commits()), secretSet(), want)
		}
	}
	lastWrite := func() secrets.Write {
		w := cm.Commits()[len(cm.Commits())-1].Secrets
		if len(w) != 1 {
			t.Fatalf("last commit writes %+v, want one secret write", w)
		}
		return w[0]
	}

	// An owner is set. Before the secret exists, the set is refused (nothing to
	// clear yet); then the owner stores one.
	for who, a := range map[string]config.Actor{"admin": admin, "key": key} {
		n := len(cm.Commits())
		refused(who+" sets", applyOne(cb, a, github, `"wayne-tech"`), false)
		untouched(who+" sets", n, false)
	}
	if err := applyOne(cb, owner, github, `"wayne-tech"`); err != nil {
		t.Fatalf("the owner sets the client secret: %v", err)
	}
	if w := lastWrite(); w.Name != secrets.Name(github) || w.Delete || w.Value.Reveal() != "wayne-tech" || !secretSet() {
		t.Fatalf("the owner's set committed %+v (set %v)", w, secretSet())
	}
	for who, a := range map[string]config.Actor{"admin": admin, "key": key} {
		n := len(cm.Commits())
		refused(who+" replaces", applyOne(cb, a, github, `"arkham-asylum"`), false)
		refused(who+" clears", clear(a), false)
		untouched(who, n, true)
	}
	if err := applyOne(cb, owner, github, `"batcave"`); err != nil {
		t.Fatalf("the owner replaces the client secret: %v", err)
	}
	if err := clear(owner); err != nil {
		t.Fatalf("the owner clears the client secret: %v", err)
	}
	if w := lastWrite(); w.Name != secrets.Name(github) || !w.Delete || secretSet() {
		t.Fatalf("the owner's clear committed %+v (set %v)", w, secretSet())
	}

	// No owner is set: the key is operator-only, whoever asks. Put the secret
	// back while an owner is set so there is something to clear.
	if err := applyOne(cb, owner, github, `"wayne-tech"`); err != nil {
		t.Fatal(err)
	}
	owned = false
	for who, a := range map[string]config.Actor{"owner actor": owner, "admin": admin, "key": key} {
		n := len(cm.Commits())
		refused(who+" sets while unowned", applyOne(cb, a, github, `"arkham-asylum"`), true)
		refused(who+" clears while unowned", clear(a), true)
		untouched(who+" while unowned", n, true)
	}
}
