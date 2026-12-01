// file: core/auth/restore_system_status_test.go
// version: 0.1.0
// guid: 5c1e8a47-b3d2-4f96-a0e8-7d24f6b19c35
// last-edited: 2026-11-29

package auth_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/internal/authstore"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/keys"
)

// The system status and the restore clamps (05-authn §4.14 step 3, SEC-16).
//
// The system status is valid for one row only, the system user's
// (auth.SystemUserID). Every exemption the restore hook grants is keyed on that
// ID, never on the status a restored or pre-swap row carries, and:
//
//   - an uncovered restore (no journal coverage) that brings any other row in
//     as system disables it and blanks its password, journaled;
//   - on an uncovered restore, a pre-swap row in the system status that is not
//     the system user is no baseline: the restored row is disabled and blanked
//     whatever its own status and hash;
//   - on an uncovered restore, a restored row the pre-swap store does not hold
//     is blanked as well as disabled, so re-enabling it never restores a
//     password the archive chose; a covered restore keeps today's model
//     (disabled, hash kept);
//   - the system user's own row is put back to status system with no password
//     by the hook and by every boot (BootWrites), whatever the archive held.
//
// Each cell asks the question that matters: after the restore, the boot writes
// and a restart, does the archive's password sign in, directly or after an
// admin re-enables the account?

const (
	clampAdminName  = "bruce-wayne"
	clampAdminID    = auth.UserID("u-bruce-wayne")
	clampName       = "selina-kyle"
	clampID         = auth.UserID("u-selina-kyle")
	preSwapPassword = "nine-lives-of-gotham"
	archivePassword = "jokers-wild-card-1"
)

// preSwapAbsent is a pre-swap store that does not hold the user.
const preSwapAbsent auth.UserStatus = "absent"

// clampPair builds the restored store (live) and the pre-swap store (prev).
// Both hold an active admin with no password. prev holds the user with
// preSwapPassword in status prevSt (none for preSwapAbsent); live holds it in
// status restored with the pre-swap store's own hash (sameHash) or one of
// archivePassword. It returns the password the restored row's hash verifies.
func clampPair(t *testing.T, prevSt, restored auth.UserStatus, sameHash bool) (live, prev *fx, pw string) {
	t.Helper()
	live, prev = newFx(t), newFx(t)
	live.user(clampAdminName, rbac.RoleAdmin)
	prev.user(clampAdminName, rbac.RoleAdmin)
	prevHash := ""
	if prevSt != preSwapAbsent {
		u := prev.withPassword(prev.user(clampName, "gotham.detective"), preSwapPassword)
		prevHash, _ = prev.st.PasswordHash(context.Background(), clampID)
		prev.edit(u, func(u *auth.User) { u.Status = prevSt })
	}
	u := live.user(clampName, "gotham.detective")
	pw = archivePassword
	if sameHash && prevHash != "" {
		u, pw = live.withHash(u, prevHash), preSwapPassword
	} else {
		u = live.withPassword(u, archivePassword)
	}
	live.edit(u, func(u *auth.User) { u.Status = restored })
	return live, prev, pw
}

// clampRestore runs the restore hook (with prev as the pre-swap store, nil for
// none), the boot writes and a restart, as the kernel's P4d does.
func clampRestore(t *testing.T, live, prev *fx, isCovered bool, lines ...journal.Revocation) {
	t.Helper()
	rc := uncovered()
	if isCovered {
		rc = covered(lines...)
	}
	var ps *authstore.Store
	if prev != nil {
		ps = prev.st
	}
	live.mustPostRestore(rc, ps)
	live.mustBootWrites(nil)
	live.rebuild()
}

// signsIn reports whether pw signs id's account in on f: directly, or after the
// admin re-enables a disabled account.
func signsIn(t *testing.T, f *fx, name string, id auth.UserID, pw string) bool {
	t.Helper()
	if _, err := f.login(name, pw, from("192.0.2.61")); err == nil {
		return true
	}
	if f.reload(id).Status != auth.StatusDisabled {
		return false
	}
	admin := f.session(f.reload(clampAdminID))
	if err := f.svc.SetStatus(context.Background(), admin, id, auth.StatusActive); err != nil {
		return false
	}
	_, err := f.login(name, pw, from("192.0.2.62"))
	return err == nil
}

func storedHash(t *testing.T, f *fx, id auth.UserID) string {
	t.Helper()
	h, err := f.st.PasswordHash(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// clampWant is the trust model, per cell, as a sign-in outcome: the archive's
// password signs in when the restored hash survives and the row ends in a
// status an admin can open (active, or disabled and re-enabled).
//
// The hash survives an uncovered restore only for a row the pre-swap store
// holds as active, pending or disabled, restored in a status other than
// system, whose hash equals the pre-swap store's; a covered restore keeps it
// for a row the pre-swap store does not hold (disabled, hash kept) and
// otherwise exactly when it equals the pre-swap store's.
//
// The row ends disabled when the pre-swap store holds it in any status but
// active or pending (or not at all), and when an uncovered restore brings it in
// as system. A covered restore that brings a non-system row in as system next
// to a pre-swap active or pending row leaves it in the system status, which
// signs in nowhere and which no admin can change; a restored pending row next
// to a pre-swap active or pending row stays pending.
func clampWant(isCovered bool, prevSt, restored auth.UserStatus, sameHash bool) bool {
	prevOpen := prevSt == auth.StatusActive || prevSt == auth.StatusPending
	var kept bool
	switch {
	case !isCovered:
		kept = sameHash && restored != auth.StatusSystem && (prevOpen || prevSt == auth.StatusDisabled)
	case prevSt == preSwapAbsent:
		kept = true
	default:
		kept = sameHash
	}
	final := restored
	if !prevOpen || (!isCovered && restored == auth.StatusSystem) {
		final = auth.StatusDisabled
	}
	return kept && (final == auth.StatusActive || final == auth.StatusDisabled)
}

// TestRestoreClamp_StatusMatrix: every pre-swap status (and none) against
// every restored status, with the archive's hash equal to the
// pre-swap store's or not, on a covered and an uncovered restore.
func TestRestoreClamp_StatusMatrix(t *testing.T) {
	prevs := []auth.UserStatus{auth.StatusActive, auth.StatusDisabled, auth.StatusPending, auth.StatusSystem, preSwapAbsent}
	for _, isCovered := range []bool{false, true} {
		for _, prevSt := range prevs {
			for _, restored := range []auth.UserStatus{auth.StatusActive, auth.StatusDisabled, auth.StatusPending, auth.StatusSystem} {
				for _, sameHash := range []bool{true, false} {
					if prevSt == preSwapAbsent && sameHash {
						continue // nothing to share a hash with
					}
					cov := map[bool]string{true: "covered", false: "uncovered"}[isCovered]
					name := fmt.Sprintf("%s/pre-swap=%s/restored=%s/same-hash=%v", cov, prevSt, restored, sameHash)
					t.Run(name, func(t *testing.T) {
						live, prev, pw := clampPair(t, prevSt, restored, sameHash)
						clampRestore(t, live, prev, isCovered)
						got := live.reload(clampID)
						if prevSt != preSwapAbsent && !sameHash && storedHash(t, live, clampID) != "" {
							t.Errorf("a hash that differs from the pre-swap store's was kept (status %s)", got.Status)
						}
						if !isCovered && got.Status == auth.StatusSystem {
							t.Errorf("an uncovered restore left a non-system row in the system status")
						}
						if !isCovered && (restored == auth.StatusSystem || prevSt == auth.StatusSystem || prevSt == preSwapAbsent) &&
							(got.Status != auth.StatusDisabled || storedHash(t, live, clampID) != "" || !got.PasswordResetRequired) {
							t.Errorf("an uncovered restore left the row %s, hash kept %v, reset required %v; want disabled and blanked",
								got.Status, storedHash(t, live, clampID) != "", got.PasswordResetRequired)
						}
						want := clampWant(isCovered, prevSt, restored, sameHash)
						if in := signsIn(t, live, clampName, clampID, pw); in != want {
							t.Errorf("the archive's password signs in = %v, want %v", in, want)
						}
					})
				}
			}
		}
	}
}

// TestRestoreClamp_SystemStatusChain: a first restore brings a row in as
// system with an archive-chosen hash, and a second, uncovered restore brings it
// back active with the same hash over the first restore's store as its
// pre-swap store. The archive's password never signs in.
func TestRestoreClamp_SystemStatusChain(t *testing.T) {
	for _, firstHasPrevious := range []bool{true, false} {
		t.Run(fmt.Sprintf("first-restore-has-pre-swap=%v", firstHasPrevious), func(t *testing.T) {
			first, prev0, _ := clampPair(t, auth.StatusActive, auth.StatusSystem, false)
			archiveHash := storedHash(t, first, clampID)
			if !firstHasPrevious {
				prev0 = nil
			}
			clampRestore(t, first, prev0, false)
			if got := first.reload(clampID); got.Status == auth.StatusSystem || storedHash(t, first, clampID) != "" {
				t.Errorf("after the first restore: status %s, hash kept %v", got.Status, storedHash(t, first, clampID) != "")
			}

			second := newFx(t)
			second.user(clampAdminName, rbac.RoleAdmin)
			second.withHash(second.user(clampName, "gotham.detective"), archiveHash)
			clampRestore(t, second, first, false)
			if signsIn(t, second, clampName, clampID, archivePassword) {
				t.Error("the archive's password signs in after the second restore")
			}
		})
	}
}

// TestRestoreClamp_SystemStatusWithoutPreSwap: with no pre-swap store (the
// fail-closed fallback), an uncovered restore still disables and blanks a
// non-system row in the system status; a covered one keeps today's model.
func TestRestoreClamp_SystemStatusWithoutPreSwap(t *testing.T) {
	for _, isCovered := range []bool{false, true} {
		t.Run(fmt.Sprintf("covered=%v", isCovered), func(t *testing.T) {
			live, _, _ := clampPair(t, auth.StatusActive, auth.StatusSystem, false)
			counts := live.mustPostRestore(map[bool]journal.RestoreContext{true: covered(), false: uncovered()}[isCovered], nil)
			got := live.reload(clampID)
			blanked := storedHash(t, live, clampID) == ""
			if isCovered {
				if got.Status != auth.StatusSystem || blanked {
					t.Errorf("covered: status %s, blanked %v; want the row as restored", got.Status, blanked)
				}
				return
			}
			if got.Status != auth.StatusDisabled || !blanked || !got.PasswordResetRequired {
				t.Errorf("uncovered: status %s, blanked %v, reset %v", got.Status, blanked, got.PasswordResetRequired)
			}
			if counts[auth.CountUsersDisabled] != 1 || counts[auth.CountPasswordsBlanked] != 1 {
				t.Errorf("counts %v, want one disable and one blank", counts)
			}
			lines := kindsBySubject(live.jrnl.lines, string(clampID))
			if lines[journal.UserDisabled] != 1 || lines[journal.PasswordChanged] != 1 {
				t.Errorf("journal lines for the row %v, want a user.disabled and a password.changed", lines)
			}
		})
	}
}

// TestRestoreClamp_SystemStatusIsNoExemption: the clamps that keep a restored
// row from outliving the journal and the pre-swap store apply to a non-system
// row in the system status like any other.
func TestRestoreClamp_SystemStatusIsNoExemption(t *testing.T) {
	t.Run("a journaled delete deletes it", func(t *testing.T) {
		live, prev, _ := clampPair(t, auth.StatusActive, auth.StatusSystem, true)
		live.mustPostRestore(covered(journal.Revocation{Kind: journal.UserDeleted, Subject: userRef(clampID)}), prev.st)
		if _, err := live.st.GetUser(context.Background(), clampID); !errors.Is(err, auth.ErrNotFound) {
			t.Fatalf("the journaled delete was not applied: %v", err)
		}
	})
	t.Run("the pre-swap standing is carried", func(t *testing.T) {
		live, prev, _ := clampPair(t, auth.StatusActive, auth.StatusSystem, true)
		prev.edit(prev.reload(clampID), func(u *auth.User) { u.SignInRestricted, u.CredentialEpoch = true, 40 })
		live.mustPostRestore(covered(), prev.st)
		if got := live.reload(clampID); !got.SignInRestricted || got.CredentialEpoch < 40 {
			t.Fatalf("the pre-swap standing was not carried: restricted %v, epoch %d", got.SignInRestricted, got.CredentialEpoch)
		}
	})
	t.Run("the restore's epoch bump reaches it", func(t *testing.T) {
		live, prev, _ := clampPair(t, auth.StatusActive, auth.StatusSystem, true)
		before := live.reload(clampID).CredentialEpoch
		live.mustPostRestore(covered(), prev.st)
		if got := live.reload(clampID); got.CredentialEpoch <= before {
			t.Fatalf("epoch %d -> %d, want a bump", before, got.CredentialEpoch)
		}
	})
	t.Run("a last-admin restriction restricts it", func(t *testing.T) {
		f := newFx(t)
		u := f.edit(f.withPassword(f.user(clampName, rbac.RoleAdmin), archivePassword), func(u *auth.User) { u.Status = auth.StatusSystem })
		if _, err := auth.RestrictLastAdmins(context.Background(), f.restoreDeps(nil, nil), []auth.UserID{u.ID}); err != nil {
			t.Fatal(err)
		}
		if got := f.reload(u.ID); !got.SignInRestricted || storedHash(t, f, u.ID) != "" {
			t.Fatalf("restricted %v, hash kept %v", got.SignInRestricted, storedHash(t, f, u.ID) != "")
		}
	})
}

// plantSystemRow gives f's system user status st and, when pw is set, that
// password, the way a restored archive can.
func plantSystemRow(t *testing.T, f *fx, st auth.UserStatus, pw string) {
	t.Helper()
	u := f.reload(auth.SystemUserID)
	if pw != "" {
		u = f.withPassword(u, pw)
	}
	f.edit(u, func(u *auth.User) { u.Status = st })
}

func systemRowRepaired(t *testing.T, f *fx) error {
	t.Helper()
	u := f.reload(auth.SystemUserID)
	if u.Status != auth.StatusSystem || u.HasPassword || storedHash(t, f, auth.SystemUserID) != "" {
		return fmt.Errorf("system user is %s with a password %v", u.Status, storedHash(t, f, auth.SystemUserID) != "")
	}
	return nil
}

// TestRestoreSystemUser_RestoredRowIsRepaired: an archive that holds the system
// user in another status with a password gets neither past the restore hook
// (which rbac's hook reads next, counting active admins) nor past the boot.
func TestRestoreSystemUser_RestoredRowIsRepaired(t *testing.T) {
	for _, isCovered := range []bool{false, true} {
		for _, withPrev := range []bool{true, false} {
			for _, st := range []auth.UserStatus{auth.StatusActive, auth.StatusDisabled, auth.StatusPending} {
				t.Run(fmt.Sprintf("covered=%v/pre-swap=%v/restored=%s", isCovered, withPrev, st), func(t *testing.T) {
					live, prev := newFx(t), newFx(t)
					live.user(clampAdminName, rbac.RoleAdmin)
					prev.user(clampAdminName, rbac.RoleAdmin)
					live.mustBootWrites(nil)
					prev.mustBootWrites(nil)
					plantSystemRow(t, live, st, archivePassword)
					live.edit(live.reload(auth.SystemUserID), func(u *auth.User) { u.Roles = []rbac.RoleName{rbac.RoleAdmin} })
					rc := uncovered()
					if isCovered {
						rc = covered()
					}
					var ps *authstore.Store
					if withPrev {
						ps = prev.st
					}
					live.mustPostRestore(rc, ps)
					if err := systemRowRepaired(t, live); err != nil {
						t.Errorf("after the restore hook: %v", err)
					}
					live.mustBootWrites(nil)
					live.rebuild()
					if err := systemRowRepaired(t, live); err != nil {
						t.Errorf("after the boot writes: %v", err)
					}
					if signsIn(t, live, string(auth.SystemUserID), auth.SystemUserID, archivePassword) {
						t.Error("the archive's password signs the system user in")
					}
				})
			}
		}
	}
}

// TestBootWrites_RepairsTheSystemUser: every boot puts the system user back to
// status system with no password, whichever half was wrong, and a boot that
// finds it right writes nothing.
func TestBootWrites_RepairsTheSystemUser(t *testing.T) {
	cases := []struct {
		name string
		st   auth.UserStatus
		pw   string
	}{
		{"active, no password", auth.StatusActive, ""},
		{"active with a password", auth.StatusActive, archivePassword},
		{"disabled with a password", auth.StatusDisabled, archivePassword},
		{"pending with a password", auth.StatusPending, archivePassword},
		{"system with a password", auth.StatusSystem, archivePassword},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFx(t)
			f.user(clampAdminName, rbac.RoleAdmin)
			f.mustBootWrites(nil)
			plantSystemRow(t, f, c.st, c.pw)
			planted := f.reload(auth.SystemUserID).Version
			f.mustBootWrites(nil)
			if err := systemRowRepaired(t, f); err != nil {
				t.Fatal(err)
			}
			repaired := f.reload(auth.SystemUserID).Version
			if repaired <= planted {
				t.Fatalf("version %d -> %d, want the repair written", planted, repaired)
			}
			f.mustBootWrites(nil)
			if again := f.reload(auth.SystemUserID).Version; again != repaired {
				t.Fatalf("a boot that found the system user right rewrote it: %d -> %d", repaired, again)
			}
			f.rebuild()
			if c.pw != "" && signsIn(t, f, string(auth.SystemUserID), auth.SystemUserID, c.pw) {
				t.Error("the planted password signs the system user in")
			}
		})
	}
}

// plantRawStatus rewrites id's stored row with status st verbatim, below the
// store's own check, as an archive can carry a status the store does not know.
func plantRawStatus(t *testing.T, f *fx, id auth.UserID, st string) {
	t.Helper()
	key := keys.Join(keys.Str("user"), keys.Str(string(id)))
	cur, err := f.authKS.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(cur[1:], &m); err != nil {
		t.Fatal(err)
	}
	m["status"] = st
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	f.commit(func(b *storage.Batch) error {
		b.Bind(f.authKS)
		if err := b.Expect(f.authKS, key, cur); err != nil {
			return err
		}
		return b.In(f.authKS).Set(key, append([]byte{cur[0]}, body...))
	})
}

// TestRestoreClamp_UnknownStatus: a status the store does not know makes the
// row undecodable (decodeUser). A restored row in one is refused everywhere and
// the hook leaves it be; a pre-swap row in one is no baseline, so the restored
// row is treated as one the pre-swap store does not hold (disabled, and on an
// uncovered restore blanked).
func TestRestoreClamp_UnknownStatus(t *testing.T) {
	t.Run("restored", func(t *testing.T) {
		live, prev, pw := clampPair(t, auth.StatusActive, auth.StatusActive, false)
		plantRawStatus(t, live, clampID, "batcave")
		clampRestore(t, live, prev, false)
		if _, err := live.login(clampName, pw, from("192.0.2.63")); err == nil {
			t.Fatal("a row in an unknown status signed in")
		}
	})
	for _, isCovered := range []bool{false, true} {
		t.Run(fmt.Sprintf("pre-swap/covered=%v", isCovered), func(t *testing.T) {
			live, prev, pw := clampPair(t, auth.StatusActive, auth.StatusActive, true)
			plantRawStatus(t, prev, clampID, "batcave")
			clampRestore(t, live, prev, isCovered)
			got := live.reload(clampID)
			if got.Status != auth.StatusDisabled || (storedHash(t, live, clampID) == "") != !isCovered {
				t.Errorf("status %s, blanked %v", got.Status, storedHash(t, live, clampID) == "")
			}
			if in := signsIn(t, live, clampName, clampID, pw); in != isCovered {
				t.Errorf("the archive's password signs in = %v, want %v", in, isCovered)
			}
		})
	}
}

// TestSetup_OnlyTheSystemUserLeavesSetupOpen: first-admin setup is open while
// the store holds no user but the system user (SystemUserID), whatever status
// that row is in. A row in the system status under any other ID is a user: it
// sets HasUsers at New and closes Setup's rescan inside its batch, so a store
// whose other rows a restore left in the system status never reopens setup.
func TestSetup_OnlyTheSystemUserLeavesSetupOpen(t *testing.T) {
	setup := func(f *fx, name string) error {
		_, err := f.svc.Setup(context.Background(), auth.SetupInput{
			Username: name, Password: "oracle-clocktower-1", BootstrapToken: f.bootToken(auth.DefaultBootstrapTokenTTL), Client: from("192.0.2.64"),
		})
		return err
	}
	for _, st := range []auth.UserStatus{auth.StatusSystem, auth.StatusActive} {
		t.Run(fmt.Sprintf("system user %s", st), func(t *testing.T) {
			f, files := bootFx(t)
			f.mustBootWrites(nil)
			plantSystemRow(t, f, st, "")
			f.svc = f.serviceWith(f.st, files)
			if f.svc.HasUsers() {
				t.Fatal("HasUsers with the system user alone")
			}
			if err := setup(f, "barbara-gordon"); err != nil {
				t.Fatalf("setup with the system user alone: %v", err)
			}
		})
	}
	t.Run("another row in the system status, at New", func(t *testing.T) {
		f, files := bootFx(t)
		f.mustBootWrites(nil)
		f.edit(f.user(clampName), func(u *auth.User) { u.Status = auth.StatusSystem })
		f.svc = f.serviceWith(f.st, files)
		if !f.svc.HasUsers() {
			t.Fatal("a row in the system status under another ID left HasUsers false")
		}
		wantErr(t, "setup over a row in the system status", setup(f, "barbara-gordon"), auth.ErrSetupClosed)
	})
	t.Run("another row in the system status, at the rescan", func(t *testing.T) {
		f, _ := bootFx(t)
		f.mustBootWrites(nil)
		// Stored behind the service (f.user would rebuild it, setting
		// HasUsers), so only Setup's rescan inside its batch can see the row.
		f.commit(func(b *storage.Batch) error {
			return f.st.PutUser(b, &auth.User{ID: clampID, Username: clampName, Status: auth.StatusSystem,
				CreatedAt: f.clock(), UpdatedAt: f.clock(), Version: 1})
		})
		if f.svc.HasUsers() {
			t.Fatal("HasUsers set before Setup ran: the cell would not reach the rescan")
		}
		wantErr(t, "setup's rescan over a row in the system status", setup(f, "barbara-gordon"), auth.ErrSetupClosed)
	})
}
