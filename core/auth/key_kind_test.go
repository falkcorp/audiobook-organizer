// file: core/auth/key_kind_test.go
// guid: 87ca34b1-dd56-49e3-ace6-d0d538f8a8ad

package auth_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
)

// mintKind creates a key of kind through CreateAPIKey.
func (f *fx) mintKind(actor *auth.Principal, kind auth.KeyKind) (string, *auth.APIKey) {
	f.t.Helper()
	raw, k, err := f.svc.CreateAPIKey(context.Background(), actor, auth.KeySpec{
		Name: "batphone", Scopes: []rbac.Permission{"gotham:patrol"}, Kind: kind, ExpiresIn: time.Hour,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return raw, k
}

// storeKey stores k as given, the way a key minted before kinds existed or by
// core itself is.
func (f *fx) storeKey(k *auth.APIKey) string {
	f.t.Helper()
	var raw auth.Token
	f.commit(func(b *storage.Batch) (err error) {
		raw, err = f.st.IssueKey(b, k)
		return err
	})
	return string(raw)
}

func TestKeyKind_EachKindHasItsOwnPrefix(t *testing.T) {
	f := newFx(t)
	dick := f.user("dick", "gotham.detective")
	me := f.session(dick)
	for kind, prefix := range map[auth.KeyKind]string{"": "mck_", auth.KeyPersonal: "mck_", auth.KeyAIApp: "mcp_"} {
		raw, k := f.mintKind(me, kind)
		if !strings.HasPrefix(raw, prefix) || k.Kind == "" {
			t.Errorf("kind %q minted %s... stored as %q, want %s", kind, raw[:4], k.Kind, prefix)
		}
		_, got := serve(t, f.svc, request(raw, ""))
		if got.p == nil || got.p.Method != auth.MethodAPIKey {
			t.Errorf("a %s key did not sign in as an API key: %+v", prefix, got.fail)
		}
	}
	// The automatic kinds, and an unknown one, are not for the asking.
	for _, kind := range []auth.KeyKind{auth.KeyBootstrap, auth.KeyStartup, auth.KeyImported, "joker"} {
		_, _, err := f.svc.CreateAPIKey(context.Background(), me, auth.KeySpec{Name: "x", Scopes: []rbac.Permission{"gotham:patrol"}, Kind: kind})
		wantErr(t, string(kind), err, auth.ErrBadInput)
	}
}

// Blocking a kind refuses its keys on every path that reads one, leaves the
// other kinds alone, and lifts without changing the key.
func TestKeyKind_BlockRefusesTheWholeKind(t *testing.T) {
	f := newFx(t)
	dick := f.user("dick", "gotham.detective")
	me := f.session(dick)
	ai, aiKey := f.mintKind(me, auth.KeyAIApp)
	own, _ := f.mintKind(me, auth.KeyPersonal)
	_, live := serve(t, f.svc, request(ai, ""))

	f.setSettings(auth.Settings{BlockedKeyKinds: []auth.KeyKind{auth.KeyAIApp}})
	if _, got := serve(t, f.svc, request(ai, "")); got.p != nil || !got.failed {
		t.Fatal("a blocked kind still signs in")
	}
	wantErr(t, "an open stream of a blocked key", f.svc.Revalidate(context.Background(), live.p), auth.ErrRevoked)
	if _, got := serve(t, f.svc, request(own, "")); got.p == nil {
		t.Fatal("blocking AI keys refused a personal one")
	}
	if got := f.status(aiKey.ID); got != auth.KeyActive {
		t.Fatalf("the block changed the key to %s", got)
	}
	f.setSettings(auth.Settings{})
	if _, got := serve(t, f.svc, request(ai, "")); got.p == nil {
		t.Fatal("the key does not work again once the block is lifted")
	}
}

// A key made with an automatic key is of the same kind, so a block reaches it.
func TestKeyKind_AKeyMadeWithAnAutomaticKeyKeepsItsKind(t *testing.T) {
	f := newFx(t)
	dick := f.user("dick", "gotham.detective")
	k := &auth.APIKey{
		Kind: auth.KeyBootstrap, Owner: dick.ID, Name: "bootstrap", Scopes: []rbac.Permission{"gotham:patrol"},
		Status: auth.KeyActive, CreatedAt: f.clock(), ExpiresAt: f.clock().Add(8 * time.Hour),
	}
	f.storeKey(k)
	raw, child := f.mintKind(f.keyPrincipal(dick, k), auth.KeyAIApp)
	if child.Kind != auth.KeyBootstrap || !strings.HasPrefix(raw, "mca_") {
		t.Fatalf("the child is %q (%s...), want the parent's kind", child.Kind, raw[:4])
	}
}

func TestKeyKind_OlderKeysAreToldByWhatCoreGaveThem(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	admin := []rbac.Permission{rbac.CoreAdmin}
	for name, c := range map[string]struct {
		k    auth.APIKey
		want auth.KeyKind
	}{
		"the start-up key":              {auth.APIKey{Name: auth.ReadOnlyKeyName}, auth.KeyStartup},
		"a bootstrap key":               {auth.APIKey{Name: "bootstrap", Scopes: admin, CreatedAt: now, ExpiresAt: now.Add(8 * time.Hour)}, auth.KeyBootstrap},
		"a person's long bootstrap key": {auth.APIKey{Name: "bootstrap", Scopes: admin, CreatedAt: now, ExpiresAt: now.Add(720 * time.Hour)}, auth.KeyPersonal},
		"a person's narrow one":         {auth.APIKey{Name: "bootstrap", Scopes: []rbac.Permission{"gotham:patrol"}, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, auth.KeyPersonal},
		"an imported key":               {auth.APIKey{Name: "kindle", Imported: true}, auth.KeyImported},
		"a new key by that name":        {auth.APIKey{Name: auth.ReadOnlyKeyName, Kind: auth.KeyPersonal}, auth.KeyPersonal},
	} {
		if got := c.k.EffectiveKind(); got != c.want {
			t.Errorf("%s is %s, want %s", name, got, c.want)
		}
	}
}

// CloseExpiredKeys closes every expired key, more than one batch of them,
// says "expire" and never "revoke", and leaves live and revoked keys alone.
func TestCloseExpiredKeys(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	dick := f.user("dick", "gotham.detective")
	me := f.session(dick)
	const pile = 105
	ids := make([]string, pile)
	for i := range ids {
		_, k := f.mintKind(me, auth.KeyPersonal) // an hour
		ids[i] = k.ID
	}
	_, revoked := f.mintKind(me, auth.KeyPersonal)
	if err := f.svc.RevokeAPIKey(ctx, me, revoked.ID); err != nil {
		t.Fatal(err)
	}
	f.advance(2 * time.Hour)
	_, live := f.mintKind(me, auth.KeyPersonal)
	lines := len(f.jrnl.lines)

	if n, err := f.svc.CloseExpiredKeys(ctx); err != nil || n != pile {
		t.Fatalf("closed %d, %v; want %d", n, err, pile)
	}
	for _, id := range ids {
		if k := f.key(id); k.Status != auth.KeyRevoked || !k.RevokedAt.Equal(k.ExpiresAt) || !k.Expired(f.clock()) {
			t.Fatalf("closed key %+v", k)
		}
	}
	if k := f.key(revoked.ID); k.Expired(f.clock()) || !k.Ended(f.clock()) {
		t.Error("a key revoked before its expiry reads as expired")
	}
	if got := f.status(live.ID); got != auth.KeyActive {
		t.Errorf("a live key was closed: %s", got)
	}
	expired := 0
	for _, a := range f.audit.recordedActions() {
		if a == "core.apikey.expire" {
			expired++
		}
	}
	if expired != pile {
		t.Errorf("%d expiry records, want %d", expired, pile)
	}
	if len(f.jrnl.lines) != lines {
		t.Error("an expiry was journaled as a revocation")
	}
	if n, err := f.svc.CloseExpiredKeys(ctx); err != nil || n != 0 {
		t.Fatalf("a second pass closed %d, %v", n, err)
	}
}
