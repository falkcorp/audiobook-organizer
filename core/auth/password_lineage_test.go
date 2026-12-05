// file: core/auth/password_lineage_test.go
// version: 1.2.0
// guid: 3b0d6e1a-5c47-4f82-9a1e-70c2d84b6f15
// last-edited: 2026-11-29

package auth_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/auth/password"
	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/keys"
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

// restoreCase is one kind of restore: the journal covers the interval, or
// the restored store is a replaced one with no coverage at all.
type restoreCase struct {
	name string
	rc   func() journal.RestoreContext
}

var restoreCases = []restoreCase{
	{"covered", func() journal.RestoreContext { return covered() }},
	{"uncovered", uncovered},
}

// restoreOver restores f over previous under rc and reports whether the
// restored password of id was blanked.
func (f *fx) restoreOver(previous *fx, id auth.UserID, rc journal.RestoreContext) (blanked bool) {
	f.t.Helper()
	f.mustPostRestore(rc, previous.st)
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

// lineageOf reads id's lineage from f's store.
func (f *fx) lineageOf(id auth.UserID) auth.Lineage {
	f.t.Helper()
	l, err := f.st.PasswordLineage(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return l
}

// rehashTo stores hash as the same password's new derivation (RehashPassword).
func (f *fx) rehashTo(id auth.UserID, hash string) {
	f.t.Helper()
	cur := f.reload(id)
	cur.Version++
	f.commit(func(b *storage.Batch) error { return f.st.RehashPassword(b, cur, hash) })
}

// plantRow rewrites id's stored row with hash and lineage as given, the way
// an archive that was not what it claimed to be would hold them.
func (f *fx) plantRow(id auth.UserID, hash, lineage string) {
	f.t.Helper()
	key := keys.Join(keys.Str("user"), keys.Str(string(id)))
	cur, err := f.authKS.Get(context.Background(), key)
	if err != nil {
		f.t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(cur[1:], &m); err != nil {
		f.t.Fatal(err)
	}
	m["password_hash"], m["password_lineage"] = hash, lineage
	body, err := json.Marshal(m)
	if err != nil {
		f.t.Fatal(err)
	}
	raw := append([]byte{'j'}, body...)
	f.commit(func(b *storage.Batch) error {
		b.Bind(f.authKS)
		if err := b.Expect(f.authKS, key, cur); err != nil {
			return err
		}
		return b.In(f.authKS).Set(key, raw)
	})
	f.rebuild()
}

// legacyPair is a restored and a pre-swap store both importing one HEAD
// bcrypt hash, as M3 does.
func legacyPair(t *testing.T) (restored, preSwap *fx, id auth.UserID, legacy string) {
	t.Helper()
	restored, preSwap = newLoginFx(t), newLoginFx(t)
	legacy = bcryptOf(t, lineagePassword)
	id = restored.importLegacy(lineageUsername, legacy)
	preSwap.importLegacy(lineageUsername, legacy)
	return restored, preSwap, id, legacy
}

// Cell 1: the same password, rehashed in the pre-swap store, is kept, covered
// or not.
func TestPasswordLineage_RehashIsNotAPasswordChange(t *testing.T) {
	for _, rc := range restoreCases {
		t.Run(rc.name, func(t *testing.T) {
			restored, preSwap, id, legacy := legacyPair(t)
			preSwap.signInRehashes(lineageUsername, lineagePassword)

			if restored.restoreOver(preSwap, id, rc.rc()) {
				t.Fatal("a rehash of the same password blanked the restored password")
			}
			if h, _ := restored.st.PasswordHash(context.Background(), id); h != legacy {
				t.Fatal("the restored hash is not the archive's")
			}
			// No reset is required: the same password signs in.
			if _, err := restored.login(lineageUsername, lineagePassword, from("192.0.2.91")); err != nil {
				t.Fatalf("sign-in with the same password after the restore: %v", err)
			}
		})
	}
}

// Cell 2: a password set after the archive, by a change or by a reset, still
// blanks the restored one, with or without a rehash before it, covered or not.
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
			for _, rc := range restoreCases {
				t.Run(name+map[bool]string{false: "", true: " after a rehash"}[rehashFirst]+"/"+rc.name, func(t *testing.T) {
					restored, preSwap, id, _ := legacyPair(t)
					if rehashFirst {
						preSwap.signInRehashes(lineageUsername, lineagePassword)
					}
					change(t, preSwap)

					if !restored.restoreOver(preSwap, id, rc.rc()) {
						t.Fatal("a password changed after the archive was not blanked")
					}
					// No hash is left to verify, so the old password is just
					// refused; the reset flag is what sends the user to a reset.
					_, err := restored.login(lineageUsername, lineagePassword, from("192.0.2.93"))
					if !errors.Is(err, auth.ErrInvalidCredentials) {
						t.Fatalf("the archived password after a blank: %v", err)
					}
					if got := restored.reload(id); !got.PasswordResetRequired {
						t.Fatal("no reset is required after the blank")
					}
				})
			}
		}
	}
}

// Cell 3: records without a lineage (written before the field) are compared
// by their hashes: equal hashes keep the password, different hashes blank it.
// A restored record that carries a lineage compares equal to a field-less
// pre-swap record holding the same hash.
func TestPasswordLineage_RecordsWithoutOneCompareByHash(t *testing.T) {
	legacy := bcryptOf(t, lineagePassword)
	other := bcryptOf(t, "red-robin-2008")
	cases := []struct {
		name        string
		restored    func(f *fx) auth.UserID
		preSwapHash string
		wantBlanked bool
	}{
		{"same hash, neither has the field",
			func(f *fx) auth.UserID { return f.importLegacy(lineageUsername, legacy) }, legacy, false},
		{"different hashes, neither has the field",
			func(f *fx) auth.UserID { return f.importLegacy(lineageUsername, legacy) }, other, true},
		{"same hash, the restored record was set",
			func(f *fx) auth.UserID {
				f.withHash(f.user(lineageUsername), legacy)
				return lineageUser
			}, legacy, false},
		{"different hashes, the restored record was set",
			func(f *fx) auth.UserID {
				f.withHash(f.user(lineageUsername), legacy)
				return lineageUser
			}, other, true},
	}
	for _, c := range cases {
		for _, rc := range restoreCases {
			t.Run(c.name+"/"+rc.name, func(t *testing.T) {
				restored, preSwap := newLoginFx(t), newLoginFx(t)
				id := c.restored(restored)
				preSwap.importLegacy(lineageUsername, c.preSwapHash)
				if got := restored.restoreOver(preSwap, id, rc.rc()); got != c.wantBlanked {
					t.Fatalf("blanked = %v, want %v", got, c.wantBlanked)
				}
			})
		}
	}
}

// Cell 4: M3 re-import. The restored store was produced by M3 from a HEAD
// bcrypt row; the pre-swap store imported the same row and the user then
// signed in and was rehashed. The password is not blanked, covered or not:
// the restored hash derives the lineage the rehash carried forward.
func TestPasswordLineage_M3ReimportAgainstARehashedPreSwapStore(t *testing.T) {
	for _, rc := range restoreCases {
		t.Run(rc.name, func(t *testing.T) {
			restored, preSwap, id, _ := legacyPair(t)
			preSwap.signInRehashes(lineageUsername, lineagePassword)

			then, now := preSwap.lineageOf(id), restored.lineageOf(id)
			if then.Effective == "" || then.Effective != now.Effective {
				t.Fatalf("lineages: pre-swap %+v, restored %+v", then, now)
			}
			if restored.restoreOver(preSwap, id, rc.rc()) {
				t.Fatal("an M3 re-import of a rehashed password blanked it")
			}
		})
	}
}

// A restored row's stored lineage is not trusted on its own: a hash the
// pre-swap store never held, next to the pre-swap store's lineage, is kept
// only when the journal covers the interval, never on an uncovered restore.
func TestPasswordLineage_AStoredLineageAloneDoesNotKeepAHash(t *testing.T) {
	for _, rc := range restoreCases {
		for _, rehashed := range []bool{false, true} {
			t.Run(rc.name+map[bool]string{false: "", true: " pre-swap rehashed"}[rehashed], func(t *testing.T) {
				restored, preSwap, id, _ := legacyPair(t)
				if rehashed {
					preSwap.signInRehashes(lineageUsername, lineagePassword)
				}
				restored.plantRow(id, bcryptOf(t, "joker-card"), preSwap.lineageOf(id).Effective)

				blanked := restored.restoreOver(preSwap, id, rc.rc())
				if want := rc.name == "uncovered"; blanked != want {
					t.Fatalf("blanked = %v on a %s restore, want %v", blanked, rc.name, want)
				}
				if blanked {
					if _, err := restored.login(lineageUsername, "joker-card", from("192.0.2.94")); err == nil {
						t.Fatal("the planted password signs in")
					}
				}
			})
		}
	}
}

// A user rehashed before the archive, the same row on both sides: only the
// equal hashes keep it on an uncovered restore (the hash-derived lineage is
// not the carried one, and nothing covers the interval).
func TestPasswordLineage_EqualHashesKeepARehashedPasswordUncovered(t *testing.T) {
	for _, rc := range restoreCases {
		t.Run(rc.name, func(t *testing.T) {
			restored, preSwap, id, _ := legacyPair(t)
			preSwap.signInRehashes(lineageUsername, lineagePassword)
			h, err := preSwap.st.PasswordHash(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			restored.rehashTo(id, h)
			if l := restored.lineageOf(id); l.Effective == l.FromHash {
				t.Fatalf("the rows should differ in carried and derived lineage: %+v", l)
			}
			if restored.restoreOver(preSwap, id, rc.rc()) {
				t.Fatal("identical rows blanked the password")
			}
		})
	}
}

// The accepted cost: the restored row is itself a rehash (its undo point was
// rehashed) and the pre-swap store is still on the bcrypt hash. The hashes
// differ and nothing derived from the restored hash names the pre-swap
// lineage, so an uncovered restore blanks (fail closed) and a covered one,
// whose stored lineages match, keeps it.
func TestPasswordLineage_ARehashedRestoreOverBcryptBlanksOnlyUncovered(t *testing.T) {
	for _, rc := range restoreCases {
		t.Run(rc.name, func(t *testing.T) {
			restored, preSwap, id, _ := legacyPair(t)
			restored.signInRehashes(lineageUsername, lineagePassword)

			blanked := restored.restoreOver(preSwap, id, rc.rc())
			if want := rc.name == "uncovered"; blanked != want {
				t.Fatalf("blanked = %v on a %s restore, want %v", blanked, rc.name, want)
			}
		})
	}
}

// A password blanked in the pre-swap store after the archive blanks the
// restored one: the pre-swap store holds no password to keep it against.
func TestPasswordLineage_APasswordBlankedPreSwapIsBlankedOnRestore(t *testing.T) {
	for _, rc := range restoreCases {
		t.Run(rc.name, func(t *testing.T) {
			restored, preSwap, id, _ := legacyPair(t)
			cur := preSwap.reload(id)
			cur.Version++
			preSwap.commit(func(b *storage.Batch) error { return preSwap.st.SetPassword(b, cur, "") })
			preSwap.rebuild()

			if !restored.restoreOver(preSwap, id, rc.rc()) {
				t.Fatal("a password blanked in the pre-swap store was kept")
			}
			if got := restored.reload(id); !got.PasswordResetRequired {
				t.Fatal("no reset is required after the blank")
			}
		})
	}
}

// carryStanding carries a pre-swap PasswordResetRequired over the restored
// row. Where the restored hash is kept, the carried flag is what refuses the
// right password at sign-in with ErrResetRequired (checkPassword verifies the
// password first, then the flag); where the hash is blanked there is nothing
// to verify and the same sign-in is ErrInvalidCredentials, the reset flag
// being reached through a reset link instead.
func TestPasswordLineage_CarriedResetFlagRefusesAKeptPassword(t *testing.T) {
	for _, rc := range restoreCases {
		t.Run(rc.name, func(t *testing.T) {
			restored, preSwap, id, _ := legacyPair(t)
			preSwap.edit(preSwap.reload(id), func(u *auth.User) { u.PasswordResetRequired = true })

			if restored.restoreOver(preSwap, id, rc.rc()) {
				t.Fatal("an unchanged password was blanked")
			}
			if got := restored.reload(id); !got.PasswordResetRequired || !got.HasPassword {
				t.Fatalf("restored user: reset required=%v hasPassword=%v, want both true", got.PasswordResetRequired, got.HasPassword)
			}
			if _, err := restored.login(lineageUsername, lineagePassword, from("192.0.2.95")); !errors.Is(err, auth.ErrResetRequired) {
				t.Fatalf("the right password with the reset flag carried over: %v, want ErrResetRequired", err)
			}
		})
	}
}

// lineageNaming returns a lineage that names plain's hash, read from a third
// store that set it: what an archive would have to hold to pass a later
// restore's derived-lineage test for a store that does not hold that hash.
func lineageNaming(t *testing.T, hash string) string {
	t.Helper()
	other := newLoginFx(t)
	other.withHash(other.user(lineageUsername), hash)
	return other.lineageOf(lineageUser).Effective
}

// Two uncovered restores in a row must not launder an archive's lineage. The
// first keeps a password (here by equal hashes) and its row carried a lineage
// naming a hash the replaced store never held; if that lineage survived the
// restore, the next restore's replaced store would hold it, and an archive
// holding the named hash would pass the derived-lineage test. A kept row
// leaves the restore with the replaced store's lineage.
func TestPasswordLineage_ARestoreDoesNotLeaveAnArchivesLineageBehind(t *testing.T) {
	store1, preSwap0, id, legacy := legacyPair(t)
	evil := bcryptOf(t, "joker-card")
	store1.plantRow(id, legacy, lineageNaming(t, evil))
	if store1.restoreOver(preSwap0, id, uncovered()) {
		t.Fatal("restore 1 blanked a password with the replaced store's own hash")
	}
	if got, want := store1.lineageOf(id).Effective, preSwap0.lineageOf(id).Effective; got != want {
		t.Fatalf("after restore 1 the lineage is the archive's, not the replaced store's")
	}

	restored2 := newLoginFx(t)
	restored2.importLegacy(lineageUsername, legacy)
	restored2.plantRow(id, evil, "")
	if !restored2.restoreOver(store1, id, uncovered()) {
		_, err := restored2.login(lineageUsername, "joker-card", from("192.0.2.99"))
		t.Fatalf("restore 2 kept a hash the replaced store never held; sign-in with it: %v", err)
	}
}

// Cell M9: a password kept by equal hashes over a pre-swap store that was itself
// rehashed. The pre-swap lineage (the carried one) is not the lineage derived
// from the shared hash, so a restore that adopted the derived lineage instead of
// the pre-swap one would leave a row that reads as a different password's: the
// post-restore lineage must be exactly the pre-swap Effective, whatever lineage
// the archive's row carried next to the hash.
func TestPasswordLineage_EqualHashesOverARehashedPreSwapAdoptTheCarriedLineage(t *testing.T) {
	for _, rc := range restoreCases {
		t.Run(rc.name, func(t *testing.T) {
			restored, preSwap, id, _ := legacyPair(t)
			preSwap.signInRehashes(lineageUsername, lineagePassword)
			rehashed, err := preSwap.st.PasswordHash(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			then := preSwap.lineageOf(id)
			if then.Effective == "" || then.Effective == then.FromHash {
				t.Fatalf("the pre-swap store should carry a lineage that differs from the derived one: %+v", then)
			}
			restored.plantRow(id, rehashed, lineageNaming(t, bcryptOf(t, "joker-card")))
			if now := restored.lineageOf(id); now.Effective == then.Effective || now.FromHash != then.FromHash {
				t.Fatalf("the archive's row should hold the same hash under another lineage: pre-swap %+v, restored %+v", then, now)
			}

			if restored.restoreOver(preSwap, id, rc.rc()) {
				t.Fatal("equal hashes blanked the password")
			}
			if got := restored.lineageOf(id); got != then {
				t.Fatalf("after the restore the lineage is %+v, want the pre-swap store's %+v", got, then)
			}
			if _, err := restored.login(lineageUsername, lineagePassword, from("192.0.2.97")); err != nil {
				t.Fatalf("the kept password no longer signs in: %v", err)
			}
		})
	}
}

// The same, for a user with no password: a row with no hash never reads a
// stored lineage, so an archive's lineage planted next to an empty hash (kept
// by equal hashes) does not become what a later restore matches against.
func TestPasswordLineage_ANoPasswordRowNeverReadsAStoredLineage(t *testing.T) {
	store1, preSwap0, id, legacy := legacyPair(t)
	evil := bcryptOf(t, "joker-card")
	store1.plantRow(id, "", "")
	preSwap0.plantRow(id, "", "")
	store1.plantRow(id, "", lineageNaming(t, evil))
	if got := store1.lineageOf(id); got != (auth.Lineage{}) {
		t.Fatalf("a row with no password reads the lineage %+v", got)
	}
	store1.mustPostRestore(uncovered(), preSwap0.st)
	store1.rebuild()

	restored2 := newLoginFx(t)
	restored2.importLegacy(lineageUsername, legacy)
	restored2.plantRow(id, evil, "")
	if !restored2.restoreOver(store1, id, uncovered()) {
		_, err := restored2.login(lineageUsername, "joker-card", from("192.0.2.98"))
		t.Fatalf("a user with no password gained one through two restores; sign-in with it: %v", err)
	}
}

// newLoginFx is loginFx for a test that needs two fixtures.
func newLoginFx(t *testing.T) *fx {
	t.Helper()
	f, _ := loginFx(t)
	return f
}
