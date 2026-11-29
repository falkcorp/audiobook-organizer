// file: core/kernel/config_owner_guard_test.go
// version: 1.0.0
// guid: 9b46dad3-7121-46a1-9727-311c9aea2b13
// last-edited: 2026-11-29

package kernel

import (
	"net/http"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/module"
)

// signalExt is an identity extension that proves nothing; the boot only reads
// its declaration.
type signalExt struct{}

func (signalExt) Name() string { return "signal" }
func (signalExt) Authenticate(*http.Request) (*auth.Assertion, error) {
	return nil, auth.ErrNoCredential
}

func ownerVerifierExt(ownerSet func() bool) auth.Extension {
	return auth.Extension{
		Authenticator: signalExt{},
		Spec:          auth.MethodSpec{Method: "ext:signal", Interactive: true, OwnerVerifier: true},
		Order:         150,
		OwnerSet:      ownerSet,
	}
}

// TestConfigBoot_OwnerVerifierWithoutOwnerSetRefusesToBoot: an app whose
// Config.Authenticators carries an owner verifier must also say whether an
// owner is set (config.Options.OwnerSet), or ProtectOwner keys would be checked
// as admin keys. The boot is the whole kernel's, so the refusal holds only if
// configInput derives OwnerVerifier from the authenticators: a direct
// bootConfig(configInput{OwnerVerifier: true}) would pass with that wiring gone.
func TestConfigBoot_OwnerVerifierWithoutOwnerSetRefusesToBoot(t *testing.T) {
	const want = "an owner verifier is configured and config.Options.OwnerSet is nil"
	c := testConfig(t, mod("batcave", func(*module.Registrar) error { return nil }))
	withCore(&c, "core.http.listen", "localhost:0")
	c.Authenticators = []auth.Extension{ownerVerifierExt(func() bool { return true })}
	_, err := newK(t, c)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("New with an owner verifier and no OwnerSet = %v, want the %q refusal", err, want)
	}

	// The same app with OwnerSet set boots, and so does one whose extensions
	// assert no owner proof without it.
	c.ConfigOptions.OwnerSet = func() bool { return true }
	mustNew(t, c)

	plain := testConfig(t, mod("batcave", func(*module.Registrar) error { return nil }))
	withCore(&plain, "core.http.listen", "localhost:0")
	ext := ownerVerifierExt(nil)
	ext.Spec.OwnerVerifier = false
	plain.Authenticators = []auth.Extension{ext}
	if _, err := newK(t, plain); err != nil && strings.Contains(err.Error(), want) {
		t.Fatalf("an extension with no owner proof was refused as an owner verifier: %v", err)
	}
}

// TestHasOwnerVerifier: any one extension with Spec.OwnerVerifier counts.
func TestHasOwnerVerifier(t *testing.T) {
	if hasOwnerVerifier(nil) {
		t.Error("no extensions: reported an owner verifier")
	}
	plain := ownerVerifierExt(nil)
	plain.Spec.OwnerVerifier = false
	if hasOwnerVerifier([]auth.Extension{plain}) {
		t.Error("a non-owner extension reported as an owner verifier")
	}
	if !hasOwnerVerifier([]auth.Extension{plain, ownerVerifierExt(func() bool { return false })}) {
		t.Error("an owner verifier among others was missed")
	}
}
