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

// TestConfigBoot_OwnerVerifierWithoutOwnerSetRefusesToBoot: an owner-verifier
// extension that carries no OwnerSet leaves config nothing to derive "an owner
// is set" from, so ProtectOwner keys would be checked as admin keys. The
// refusal holds only if configInput derives OwnerVerifier from the
// authenticators: a direct bootConfig(configInput{OwnerVerifier: true}) would
// pass with that wiring gone.
func TestConfigBoot_OwnerVerifierWithoutOwnerSetRefusesToBoot(t *testing.T) {
	const want = "an owner verifier is configured and config.Options.OwnerSet is nil"
	c := testConfig(t, mod("batcave", func(*module.Registrar) error { return nil }))
	withCore(&c, "core.http.listen", "localhost:0")
	c.Authenticators = []auth.Extension{ownerVerifierExt(nil)}
	_, err := newK(t, c)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("New with an owner verifier that carries no OwnerSet = %v, want the %q refusal", err, want)
	}

	// The same extension with its OwnerSet boots, and so does one that asserts no
	// owner proof: each leg must boot, not merely avoid this refusal.
	c.Authenticators = []auth.Extension{ownerVerifierExt(func() bool { return true })}
	mustNew(t, c)

	plain := testConfig(t, mod("batcave", func(*module.Registrar) error { return nil }))
	withCore(&plain, "core.http.listen", "localhost:0")
	ext := ownerVerifierExt(nil)
	ext.Spec.OwnerVerifier = false
	plain.Authenticators = []auth.Extension{ext}
	mustNew(t, plain)
}

// TestOwnerSetOf: config's "is an owner set" is derived from the app's owner
// verifiers, the owner half of core.auth.owner.required's rule, and read at
// write time. An app cannot pass its own: one that said "false" would turn every
// ProtectOwner key into an admin key.
func TestOwnerSetOf(t *testing.T) {
	if ownerSetOf(nil) != nil {
		t.Error("no extensions: derived an OwnerSet")
	}
	plain := ownerVerifierExt(func() bool { return true })
	plain.Spec.OwnerVerifier = false
	if ownerSetOf([]auth.Extension{plain}) != nil {
		t.Error("an extension that is not an owner verifier fed the derivation")
	}
	if ownerSetOf([]auth.Extension{ownerVerifierExt(nil)}) != nil {
		t.Error("a verifier with no OwnerSet derived a function")
	}
	var a, b bool
	f := ownerSetOf([]auth.Extension{
		plain,
		ownerVerifierExt(func() bool { return a }),
		ownerVerifierExt(func() bool { return b }),
	})
	if f == nil {
		t.Fatal("two owner verifiers derived nothing")
	}
	if f() {
		t.Error("no verifier reports an owner, yet an owner is set")
	}
	b = true // read at call time, from any verifier
	if !f() {
		t.Error("a verifier reports an owner set, and the derivation did not follow it")
	}
	b, a = false, true
	if !f() {
		t.Error("the first verifier's owner was missed")
	}
}

// TestConfigInput_OwnerSetIsDerivedFromTheAuthenticators: the kernel's own
// configInput, which feeds every config store the boot builds, carries the
// derived function and follows the extension live. The books boot cells prove
// the same end to end; this holds the kernel half without an app.
func TestConfigInput_OwnerSetIsDerivedFromTheAuthenticators(t *testing.T) {
	var set bool
	c := testConfig(t, mod("batcave", func(*module.Registrar) error { return nil }))
	withCore(&c, "core.http.listen", "localhost:0")
	c.Authenticators = []auth.Extension{ownerVerifierExt(func() bool { return set })}
	k := mustNew(t, c)
	in := k.configInput(t.Context())
	if in.OwnerSet == nil {
		t.Fatal("configInput carries no OwnerSet for an app with an owner verifier")
	}
	if in.OwnerSet() {
		t.Error("an owner is set before the extension says so")
	}
	set = true
	if !in.OwnerSet() {
		t.Error("the owner the extension reports was not seen")
	}
	if !in.operatorOptions().OwnerSet() {
		t.Error("operatorOptions dropped the derived OwnerSet")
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

// TestConfigBoot_OwnerKeysOperatorOnlyWithoutOwnerSetRefusesToBoot: an app that
// makes ProtectOwner keys operator-only until an owner is set
// (config.Options.OwnerKeysOperatorOnlyUntilOwnerSet) needs an owner verifier
// to derive "an owner is set" from. Without one "no owner" would be permanent
// and every ProtectOwner key refused through the API for ever. The flag
// travels through the kernel's own configInput, so the refusal holds only if
// that wiring carries it.
func TestConfigBoot_OwnerKeysOperatorOnlyWithoutOwnerSetRefusesToBoot(t *testing.T) {
	const want = "OwnerKeysOperatorOnlyUntilOwnerSet is set and there is no owner-verifier extension"
	c := testConfig(t, mod("batcave", func(*module.Registrar) error { return nil }))
	withCore(&c, "core.http.listen", "localhost:0")
	c.ConfigOptions.OwnerKeysOperatorOnlyUntilOwnerSet = true
	_, err := newK(t, c)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("New with the operator-only flag and no owner verifier = %v, want the %q refusal", err, want)
	}

	// With an owner verifier it boots, and every store is built with the flag:
	// the kernel's input carries it, and so do the options of every store it
	// builds.
	c.Authenticators = []auth.Extension{ownerVerifierExt(func() bool { return false })}
	k := mustNew(t, c)
	in := k.configInput(t.Context())
	if !in.OwnerKeysOperatorOnlyUntilOwnerSet {
		t.Error("configInput dropped OwnerKeysOperatorOnlyUntilOwnerSet")
	}
	if !in.operatorOptions().OwnerKeysOperatorOnlyUntilOwnerSet {
		t.Error("operatorOptions dropped OwnerKeysOperatorOnlyUntilOwnerSet")
	}

	// Without the flag an app with no owner verifier boots: the new guard is not
	// an owner-verifier guard.
	plain := testConfig(t, mod("batcave", func(*module.Registrar) error { return nil }))
	withCore(&plain, "core.http.listen", "localhost:0")
	mustNew(t, plain)
}
