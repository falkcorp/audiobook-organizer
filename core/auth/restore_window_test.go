// file: core/auth/restore_window_test.go
// version: 1.0.0
// guid: 5d2c8e17-93a4-4f60-b1d8-7e0a64c9f283
// last-edited: 2026-11-29

package auth_test

import (
	"context"
	"errors"
	"testing"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/rbac"
)

// What a covered restore does with the credentials of a window: the restored
// store was served after it was placed and before the hooks ran (the build before
// the upgrade, started on it as a rollback does). Sessions and one-time tokens of
// that window are deleted by the sign-in step whatever the coverage, and an API
// key the pre-swap store does not hold needs confirmation; a key it holds keeps
// the more restrictive status of the two, so one left alone stays active.

// TestPostRestore_CoveredWindowCredentialsDoNotSurvive: with a pre-swap store and
// a journal covering the interval, a session, a temp-login link and an invite
// minted in the window are gone, a key minted in it needs confirmation, a key held
// by both stays active and a key revoked in both stays revoked.
func TestPostRestore_CoveredWindowCredentialsDoNotSurvive(t *testing.T) {
	live, prev := newFx(t), newFx(t)
	for _, f := range []*fx{live, prev} {
		f.user("dick-grayson", "gotham.detective")
		f.user("bruce-wayne", rbac.RoleAdmin)
	}
	importKey(t, live, "key-redbird", "u-dick-grayson", auth.KeyActive, "gotham:patrol")
	importKey(t, prev, "key-redbird", "u-dick-grayson", auth.KeyActive, "gotham:patrol")
	importKey(t, live, "key-batarang", "u-dick-grayson", auth.KeyRevoked, "gotham:patrol")
	importKey(t, prev, "key-batarang", "u-dick-grayson", auth.KeyRevoked, "gotham:patrol")
	importKey(t, live, "key-window", "u-dick-grayson", auth.KeyActive, "gotham:patrol") // minted in the window: the pre-swap store lacks it
	importKey(t, live, "key-window-off", "u-dick-grayson", auth.KeyDisabled, "gotham:patrol")

	dick := live.reload("u-dick-grayson")
	sess, err := live.svc.IssueSession(context.Background(), dick, auth.OriginPassword, false, from("192.0.2.40"))
	if err != nil {
		t.Fatal(err)
	}
	admin := live.session(live.reload("u-bruce-wayne"))
	temp := live.mintTemp(admin, dick.ID, false)
	inviteTok, _ := live.invite(admin, detectiveInvite("huntress"))

	live.mustPostRestore(covered(), prev.st)

	for id, want := range map[string]auth.KeyStatus{
		"key-redbird": auth.KeyActive, "key-batarang": auth.KeyRevoked,
		"key-window": auth.KeyNeedsConfirmation, "key-window-off": auth.KeyNeedsConfirmation,
	} {
		if got := live.status(id); got != want {
			t.Errorf("%s is %q, want %q", id, got, want)
		}
	}
	if _, err := live.st.SessionByToken(context.Background(), auth.Token(sess.Token)); !errors.Is(err, auth.ErrNotFound) {
		t.Errorf("a session minted in the window survives: %v", err)
	}
	if _, err := live.svc.ConsumeTempLogin(context.Background(), temp, "", from("192.0.2.41")); err == nil {
		t.Error("a temp-login link minted in the window still opens a session")
	}
	if _, err := live.svc.LookupInvite(context.Background(), inviteTok, from("192.0.2.42")); err == nil {
		t.Error("an invite minted in the window still resolves")
	}
}
