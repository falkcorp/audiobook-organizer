// file: core/auth/login_email_test.go
// guid: 7d3c1e0a-5b2f-4a8e-9c61-2f4e8b0d7a93

package auth_test

import (
	"context"
	"errors"
	"testing"

	"github.com/falkcorp/mediacore/auth"
)

// Sign-in takes a username or the account's e-mail address, compared as
// SameEmail compares (case and surrounding space do not matter), on the web
// door and the compat (Audiobookshelf) door alike; the session is the
// account's, whichever name was typed.
func TestLogin_ByEmail(t *testing.T) {
	f, _ := loginFx(t)
	bruce := f.withPassword(f.mailUser("brucewayne", "bruce@wayne.example", false), "i-am-the-night")
	c := from("192.0.2.80")
	for _, name := range []string{"bruce@wayne.example", "  Bruce@Wayne.Example ", "brucewayne"} {
		sess, err := f.login(name, "i-am-the-night", c)
		if err != nil {
			t.Fatalf("Login(%q): %v", name, err)
		}
		rec, err := f.st.SessionByToken(context.Background(), auth.Token(sess.Token))
		if err != nil || rec.UserID != bruce.ID {
			t.Fatalf("Login(%q) opened %+v, %v; want a session of %s", name, rec, err, bruce.ID)
		}
	}
	if _, err := f.login("bruce@wayne.example", "wrong", c); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("a wrong password by address: %v", err)
	}
}

// The compat door (Audiobookshelf's sign-in) resolves an address the same way.
func TestCompat_VerifyPasswordByEmail(t *testing.T) {
	f, c := compatFx(t)
	tim := f.withPassword(f.mailUser("tim-drake", "tim@wayne.example", false), "utility-belt-7")
	u, err := c.VerifyPassword(context.Background(), " TIM@wayne.example", "utility-belt-7", from("192.0.2.86"))
	if err != nil || u.ID != tim.ID {
		t.Fatalf("compat VerifyPassword by address = %v, %v", u, err)
	}
}

// An unknown address answers as an unknown username does: one derivation,
// ErrInvalidCredentials, charged to the submitted name.
func TestLogin_ByUnknownEmailCostsTheSame(t *testing.T) {
	f, _ := loginFx(t)
	f.withPassword(f.mailUser("alfred", "alfred@wayne.example", false), "earl-grey")
	before := f.derivations()
	_, err := f.login("nobody@wayne.example", "earl-grey", from("192.0.2.81"))
	if !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("unknown address: %v", err)
	}
	if got := f.derivations() - before; got != 1 {
		t.Fatalf("an unknown address cost %d derivations, want 1", got)
	}
	if n := auth.LoginThrottleOf(f.svc).AccountFailures(auth.AccountKey("nobody@wayne.example")); n != 1 {
		t.Fatalf("an unknown address was charged %d times, want 1", n)
	}
}

// A username wins over an address: the name is looked up as a username
// first, and only a name no username matches is read as an address.
func TestLogin_UsernameWinsOverEmail(t *testing.T) {
	f, _ := loginFx(t)
	named := f.withPassword(f.user("dick@gotham.example"), "nightwing")
	// Written straight to the store, past the service's refusal, as a row from
	// before the rule would be.
	other := f.withPassword(f.mailUser("dick", "selina@gotham.example", false), "catwoman")
	f.edit(other, func(u *auth.User) { u.Email = "dick@gotham.example" })
	if _, err := f.login("dick@gotham.example", "catwoman", from("192.0.2.82")); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("the address holder's password signed in through another account's username: %v", err)
	}
	sess, err := f.login("dick@gotham.example", "nightwing", from("192.0.2.82"))
	if err != nil {
		t.Fatal(err)
	}
	if rec, _ := f.st.SessionByToken(context.Background(), auth.Token(sess.Token)); rec.UserID != named.ID {
		t.Fatalf("session of %s, want the username's account %s", rec.UserID, named.ID)
	}
}

// An address two accounts hold (rows from before addresses were unique) signs
// neither in: sign-in never picks between two accounts.
func TestLogin_AmbiguousEmailSignsNobodyIn(t *testing.T) {
	f, _ := loginFx(t)
	a := f.withPassword(f.mailUser("jason", "robin@gotham.example", false), "red-hood")
	b := f.withPassword(f.mailUser("tim", "tim@gotham.example", false), "red-robin")
	b = f.edit(b, func(u *auth.User) { u.Email = "ROBIN@gotham.example" })
	for _, pw := range []string{"red-hood", "red-robin"} {
		if _, err := f.login("robin@gotham.example", pw, from("192.0.2.83")); !errors.Is(err, auth.ErrInvalidCredentials) {
			t.Fatalf("an address two accounts hold signed in with %q: %v", pw, err)
		}
	}
	// Each still signs in by username.
	for _, u := range []*auth.User{a, b} {
		pw := map[string]string{"jason": "red-hood", "tim": "red-robin"}[u.Username]
		if _, err := f.login(u.Username, pw, from("192.0.2.84")); err != nil {
			t.Fatalf("%s by username: %v", u.Username, err)
		}
	}
}

// A disabled account found by its address is refused as it is by username,
// after the derivation.
func TestLogin_ByEmailHonoursStatus(t *testing.T) {
	f, _ := loginFx(t)
	f.edit(f.withPassword(f.mailUser("harvey", "harvey@gotham.example", false), "two-face"), func(u *auth.User) { u.Status = auth.StatusDisabled })
	if _, err := f.login("harvey@gotham.example", "two-face", from("192.0.2.85")); !errors.Is(err, auth.ErrInactiveUser) {
		t.Fatalf("a disabled account by address: %v, want ErrInactiveUser", err)
	}
}
