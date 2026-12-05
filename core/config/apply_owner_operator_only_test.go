// file: core/config/apply_owner_operator_only_test.go
// version: 1.0.0
// guid: 4c1f0e52-8d37-4a96-b0e1-2f7a93c5d618
// last-edited: 2026-11-29

package config_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/config"
)

// TestApply_OwnerKeysOperatorOnlyUntilOwnerSet pins verdict() for a ProtectOwner
// key over every combination of the store's mode (the flag off or on), what
// OwnerSet reports (nil, false, true) and who writes. The single-actor cell
// TestOwnerTrustRootKeysAreOwnerProtected stays the default mode's proof.
func TestApply_OwnerKeysOperatorOnlyUntilOwnerSet(t *testing.T) {
	type actorCase struct {
		name string
		a    config.Actor
		// admin: an interactive actor holding core:admin, the floor for any
		// protected key through Apply.
		admin bool
		owner bool
	}
	withOwner := func(a config.Actor) config.Actor { a.Owner = true; return a }
	notInteractive := func(a config.Actor) config.Actor { a.Interactive = false; return a }
	actors := []actorCase{
		{name: "interactive admin without owner proof", a: admin(), admin: true},
		{name: "interactive admin with owner proof", a: withOwner(admin()), admin: true, owner: true},
		// An API key: every permission, never interactive.
		{name: "API key with admin scope", a: notInteractive(admin())},
		{name: "API key with admin scope and owner proof", a: notInteractive(withOwner(admin())), owner: true},
		// The process's own writes (internal/config.InternalActor's shape).
		{name: "internal actor", a: withOwner(admin()), admin: true, owner: true},
		{name: "settings manager without admin", a: manager()},
		{name: "authentication off", a: authOff()},
	}
	type ownerState struct {
		name string
		set  func() bool // nil: Options.OwnerSet is nil
		is   bool
	}
	states := []ownerState{
		{name: "OwnerSet nil", set: nil},
		{name: "OwnerSet false", set: func() bool { return false }},
		{name: "OwnerSet true", set: func() bool { return true }, is: true},
	}
	for _, operatorOnly := range []bool{false, true} {
		for _, st := range states {
			for _, ac := range actors {
				name := "flag=" + map[bool]string{false: "off", true: "on"}[operatorOnly] + "/" + st.name + "/" + ac.name
				t.Run(name, func(t *testing.T) {
					r := started(t, rigOpts{o: config.Options{OwnerSet: st.set, OwnerKeysOperatorOnlyUntilOwnerSet: operatorOnly}})
					before := r.state()
					_, err := r.apply(ac.a, map[config.Path]string{kOwner: `"bruce@example.com"`})

					var want bool
					switch {
					case st.is:
						want = ac.admin && ac.owner
					case operatorOnly:
						want = false
					default:
						want = ac.admin
					}
					if want {
						if err != nil {
							t.Fatalf("want the write to succeed, got %v", err)
						}
						return
					}
					if !errors.Is(err, config.ErrProtected) {
						t.Fatalf("err = %v, want ErrProtected", err)
					}
					var pe *config.ProtectedError
					if !errors.As(err, &pe) || pe.Need != config.ProtectOwner || pe.Path != kOwner {
						t.Fatalf("err = %v, want *ProtectedError{Path: %s, Need: ProtectOwner}", err, kOwner)
					}
					// OperatorOnly is the reason only when no credential could have
					// met the key: the flag is on and no owner is set. An owner set
					// (or the flag off) is an ordinary "needs a stronger credential".
					wantOperatorOnly := operatorOnly && !st.is
					if pe.OperatorOnly != wantOperatorOnly {
						t.Errorf("OperatorOnly = %v, want %v", pe.OperatorOnly, wantOperatorOnly)
					}
					if got := strings.Contains(err.Error(), "operator layers"); got != wantOperatorOnly {
						t.Errorf("error text %q names the operator layers = %v, want %v", err, got, wantOperatorOnly)
					}
					refused(t, r, before, 0)
				})
			}
		}
	}
}

// TestApply_OwnerKeysOperatorOnly_AdminKeysUnaffected: the flag changes
// ProtectOwner and nothing else. An interactive admin still writes a
// ProtectAdmin key while no owner is set.
func TestApply_OwnerKeysOperatorOnly_AdminKeysUnaffected(t *testing.T) {
	r := started(t, rigOpts{o: config.Options{
		OwnerSet:                           func() bool { return false },
		OwnerKeysOperatorOnlyUntilOwnerSet: true,
	}})
	if _, err := r.apply(admin(), map[config.Path]string{kPath: `"/batcave"`}); err != nil {
		t.Fatalf("a ProtectAdmin key with no owner set: %v", err)
	}
}

// TestApply_OwnerKeysOperatorOnly_ReadsOwnerSetAtWriteTime: the verdict follows
// OwnerSet's answer at the moment of the write, so the first owner opens the
// owner-only rule and nothing is cached from before.
func TestApply_OwnerKeysOperatorOnly_ReadsOwnerSetAtWriteTime(t *testing.T) {
	var set bool
	r := started(t, rigOpts{o: config.Options{
		OwnerSet:                           func() bool { return set },
		OwnerKeysOperatorOnlyUntilOwnerSet: true,
	}})
	proof := admin()
	proof.Owner = true
	if _, err := r.apply(proof, map[config.Path]string{kOwner: `"bruce@example.com"`}); !errors.Is(err, config.ErrProtected) {
		t.Fatalf("no owner set, owner proof: err = %v, want ErrProtected", err)
	}
	set = true
	if _, err := r.apply(admin(), map[config.Path]string{kOwner: `"selina@example.com"`}); !errors.Is(err, config.ErrProtected) {
		t.Fatalf("owner set, no proof: err = %v, want ErrProtected", err)
	}
	if _, err := r.apply(proof, map[config.Path]string{kOwner: `"selina@example.com"`}); err != nil {
		t.Fatalf("owner set, owner proof: %v", err)
	}
}
