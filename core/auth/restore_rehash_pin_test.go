// file: core/auth/restore_rehash_pin_test.go
// version: 1.0.0
// guid: 0b7e4c52-6d19-4a83-9f2e-c1d85a3b7e40
// last-edited: 2026-11-29

package auth_test

import (
	"context"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// TestPostRestore_TodaysBehaviourARehashedSamePasswordIsBlanked pins what the
// restore does today, not what it should do: the pre-swap comparison looks at the
// password hash bytes, and a sign-in after the flip re-stores a legacy bcrypt hash
// as argon2id without changing the password. So a covered restore of a store that
// holds the bcrypt hash, over one that holds the argon2id hash of the SAME
// password, blanks the account's password and requires a reset.
//
// It fails closed (the person is asked for a reset, nothing is let in). A separate
// change compares password lineage instead of hash bytes; when it lands this cell
// flips to expecting the restored hash to be kept and no reset to be required.
func TestPostRestore_TodaysBehaviourARehashedSamePasswordIsBlanked(t *testing.T) {
	live, prev := newFx(t), newFx(t)
	legacy, err := bcrypt.GenerateFromPassword([]byte("utility-belt"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	live.withHash(live.user("tim-drake", "gotham.detective"), string(legacy))
	_, rehashed, err := live.hasher.Hash("utility-belt")
	if err != nil {
		t.Fatal(err)
	}
	if rehashed == string(legacy) {
		t.Fatal("premise: the rehash is the legacy hash")
	}
	prev.withHash(prev.user("tim-drake", "gotham.detective"), rehashed)

	live.mustPostRestore(covered(), prev.st)

	h, err := live.st.PasswordHash(context.Background(), "u-tim-drake")
	if err != nil {
		t.Fatal(err)
	}
	u := live.reload("u-tim-drake")
	if h != "" || !u.PasswordResetRequired || u.HasPassword {
		t.Errorf("today's behaviour changed: hash kept=%v reset required=%v has password=%v; want the password blanked and a reset required (update this cell with the lineage change)",
			h != "", u.PasswordResetRequired, u.HasPassword)
	}
}
