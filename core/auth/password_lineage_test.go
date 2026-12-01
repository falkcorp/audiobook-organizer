// file: core/auth/password_lineage_test.go
// version: 1.0.0
// guid: 3b0d6e1a-5c47-4f82-9a1e-70c2d84b6f15
// last-edited: 2026-11-29

package auth_test

import (
	"context"
	"errors"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/auth/password"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
)

// A restore compares the restored password with the pre-swap one by lineage,
// not by hash: a sign-in after the flip rehashes a bcrypt password to
// argon2id, which is a new hash of the password the archive holds, not a new
// password. Only a password set since the archive blanks the restored one.

const (
	lineageUser     = auth.UserID("u-tim-drake")
	lineageUsername = "tim-drake"
	lineagePassword = "utility-belt"
)

func bcryptOf(t *testing.T, plain string) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(plain), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return string(h)
}

// importLegacy stores the user the way the cutover's M3 step does
// (auth.Importer.ImportUser): the HEAD hash as it was, no lineage written.
func (f *fx) importLegacy(name, hash string) auth.UserID {
	f.t.Helper()
	id := auth.UserID("u-" + name)
	f.commit(func(b *storage.Batch) error {
		return f.st.ImportUser(b, &auth.User{
			ID: id, Username: name, Status: auth.StatusActive, Version: 1,
			CreatedAt: f.clock(), UpdatedAt: f.clock(),
		}, hash)
	})
	f.rebuild()
	return id
}

// signInRehashes signs name in and fails unless the stored hash became argon2id.
func (f *fx) signInRehashes(name, plain string) {
	f.t.Helper()
	if _, err := f.login(name, plain, from("192.0.2.90")); err != nil {
		f.t.Fatalf("sign-in of %s: %v", name, err)
	}
	h, err := f.st.PasswordHash(context.Background(), auth.UserID("u-"+name))
	if err != nil {
		f.t.Fatal(err)
	}
	if password.AlgoOf(h) != password.AlgoArgon2id {
		f.t.Fatalf("hash of %s after sign-in is %q, want argon2id", name, password.AlgoOf(h))
	}
}

// restoreOver restores f over previous (covered) and reports whether the
// restored password of id was blanked.
func (f *fx) restoreOver(previous *fx, id auth.UserID) (blanked bool) {
	f.t.Helper()
	f.mustPostRestore(covered(), previous.st)
	f.rebuild()
	u := f.reload(id)
	h, err := f.st.PasswordHash(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	if blanked = h == ""; blanked != (u.PasswordResetRequired && !u.HasPassword) {
		f.t.Fatalf("hash blanked=%v but reset required=%v hasPassword=%v", blanked, u.PasswordResetRequired, u.HasPassword)
	}
	return blanked
}

// Cell 1: the same password, rehashed in the pre-swap store, is kept.
func TestPasswordLineage_RehashIsNotAPasswordChange(t *testing.T) {
	restored, preSwap := newLoginFx(t), newLoginFx(t)
	legacy := bcryptOf(t, lineagePassword)
	id := restored.importLegacy(lineageUsername, legacy)
	preSwap.importLegacy(lineageUsername, legacy)
	preSwap.signInRehashes(lineageUsername, lineagePassword)

	if restored.restoreOver(preSwap, id) {
		t.Fatal("a rehash of the same password blanked the restored password")
	}
	if h, _ := restored.st.PasswordHash(context.Background(), id); h != legacy {
		t.Fatal("the restored hash is not the archive's")
	}
	// No reset is required: the same password signs in.
	if _, err := restored.login(lineageUsername, lineagePassword, from("192.0.2.91")); err != nil {
		t.Fatalf("sign-in with the same password after the restore: %v", err)
	}
}

// Cell 2: a password set after the archive, by a change or by a reset, still
// blanks the restored one, with or without a rehash before it.
func TestPasswordLineage_ARealChangeBlanksTheRestoredPassword(t *testing.T) {
	changers := map[string]func(t *testing.T, f *fx){
		"change": func(t *testing.T, f *fx) {
			actor := f.signedIn(f.reload(lineageUser))
			if err := f.svc.ChangeOwnPassword(context.Background(), actor, lineagePassword, "red-robin-2008"); err != nil {
				t.Fatalf("ChangeOwnPassword: %v", err)
			}
		},
		"reset": func(t *testing.T, f *fx) {
			admin := f.user("bruce-wayne", rbac.RoleAdmin)
			tok := f.mintTemp(f.session(admin), lineageUser, true)
			if _, err := f.svc.ConsumeTempLogin(context.Background(), tok, "red-robin-2008", from("192.0.2.92")); err != nil {
				t.Fatalf("ConsumeTempLogin: %v", err)
			}
		},
	}
	for name, change := range changers {
		for _, rehashFirst := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "", true: " after a rehash"}[rehashFirst], func(t *testing.T) {
				restored, preSwap := newLoginFx(t), newLoginFx(t)
				legacy := bcryptOf(t, lineagePassword)
				id := restored.importLegacy(lineageUsername, legacy)
				preSwap.importLegacy(lineageUsername, legacy)
				if rehashFirst {
					preSwap.signInRehashes(lineageUsername, lineagePassword)
				}
				change(t, preSwap)

				if !restored.restoreOver(preSwap, id) {
					t.Fatal("a password changed after the archive was not blanked")
				}
				_, err := restored.login(lineageUsername, lineagePassword, from("192.0.2.93"))
				if !errors.Is(err, auth.ErrResetRequired) && !errors.Is(err, auth.ErrInvalidCredentials) {
					t.Fatalf("the archived password after a blank: %v", err)
				}
				if got := restored.reload(id); !got.PasswordResetRequired {
					t.Fatal("no reset is required after the blank")
				}
			})
		}
	}
}

// Cell 3: records without a lineage (written before the field) are compared
// by their hashes: equal hashes keep the password, different hashes blank it.
// A restored record that carries a lineage compares equal to a field-less
// pre-swap record holding the same hash.
func TestPasswordLineage_RecordsWithoutOneCompareByHash(t *testing.T) {
	legacy := bcryptOf(t, lineagePassword)
	cases := []struct {
		name        string
		restored    func(f *fx) auth.UserID
		preSwap     func(f *fx) auth.UserID
		wantBlanked bool
	}{
		{"same hash, neither has the field",
			func(f *fx) auth.UserID { return f.importLegacy(lineageUsername, legacy) },
			func(f *fx) auth.UserID { return f.importLegacy(lineageUsername, legacy) }, false},
		{"different hashes, neither has the field",
			func(f *fx) auth.UserID { return f.importLegacy(lineageUsername, legacy) },
			func(f *fx) auth.UserID { return f.importLegacy(lineageUsername, bcryptOf(t, "red-robin-2008")) }, true},
		{"same hash, the restored record was set",
			func(f *fx) auth.UserID {
				f.withHash(f.user(lineageUsername), legacy)
				return lineageUser
			},
			func(f *fx) auth.UserID { return f.importLegacy(lineageUsername, legacy) }, false},
		{"different hashes, the restored record was set",
			func(f *fx) auth.UserID {
				f.withHash(f.user(lineageUsername), legacy)
				return lineageUser
			},
			func(f *fx) auth.UserID { return f.importLegacy(lineageUsername, bcryptOf(t, "red-robin-2008")) }, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			restored, preSwap := newLoginFx(t), newLoginFx(t)
			id := c.restored(restored)
			c.preSwap(preSwap)
			if got := restored.restoreOver(preSwap, id); got != c.wantBlanked {
				t.Fatalf("blanked = %v, want %v", got, c.wantBlanked)
			}
		})
	}
}

// Cell 4: M3 re-import. The restored store was produced by M3 from a HEAD
// bcrypt row; the pre-swap store imported the same row and the user then
// signed in and was rehashed. The password is not blanked. The pre-swap store
// is read back through its own lineage, so this holds only because the import
// and the rehash agree on it.
func TestPasswordLineage_M3ReimportAgainstARehashedPreSwapStore(t *testing.T) {
	restored, preSwap := newLoginFx(t), newLoginFx(t)
	head := bcryptOf(t, lineagePassword)
	id := restored.importLegacy(lineageUsername, head)
	preSwap.importLegacy(lineageUsername, head)
	preSwap.signInRehashes(lineageUsername, lineagePassword)

	then, err := preSwap.st.PasswordLineage(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	now, err := restored.st.PasswordLineage(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if then == "" || then != now {
		t.Fatalf("lineages: pre-swap %q, restored %q", then, now)
	}
	if restored.restoreOver(preSwap, id) {
		t.Fatal("an M3 re-import of a rehashed password blanked it")
	}
}

// newLoginFx is loginFx for a test that needs two fixtures.
func newLoginFx(t *testing.T) *fx {
	t.Helper()
	f, _ := loginFx(t)
	return f
}
