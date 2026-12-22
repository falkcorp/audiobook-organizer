// file: internal/server/invite_guest_access_test.go
// guid: 7a4c2e91-5d38-4b06-8f1a-c9e3b6d2a457

package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/falkcorp/audiobook-organizer/internal/activity"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/cfaccesspolicy"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/mediacore/integrations"
	imail "github.com/falkcorp/mediacore/integrations/notify/mail"
)

// fakeGuestPolicy records EnsureEmail and RemoveEmail calls. When entered
// and release are set, EnsureEmail signals entered and then blocks until
// release is closed (without holding mu, so RemoveEmail is not blocked).
type fakeGuestPolicy struct {
	mu      sync.Mutex
	emails  []string
	removed []string
	res     cfaccesspolicy.Result
	err     error
	// removeErr, when set, is returned by RemoveEmail alongside Removed.
	removeErr error
	entered   chan struct{}
	release   chan struct{}
}

func (f *fakeGuestPolicy) RemoveEmail(_ context.Context, email string) (cfaccesspolicy.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, email)
	return cfaccesspolicy.Removed, f.removeErr
}

func (f *fakeGuestPolicy) EnsureEmail(_ context.Context, email string) (cfaccesspolicy.Result, error) {
	if f.entered != nil {
		f.entered <- struct{}{}
		<-f.release
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.emails = append(f.emails, email)
	return f.res, f.err
}

// createEmailInvite creates an invite by a fresh user with creatorRole and,
// when emailed, records it as delivered to its address.
func createEmailInvite(t *testing.T, store database.Store, creatorRole string, emailed bool, token, username, email string) {
	t.Helper()
	creator, err := store.CreateUser("creator-"+token[:6], "creator-"+token[:6]+"@admins.example.com", "bcrypt", "h", []string{creatorRole}, "active")
	if err != nil {
		t.Fatal(err)
	}
	inv, err := store.CreateInvite(&database.Invite{Token: token, Username: username, Email: email, RoleID: "viewer",
		CreatedByUserID: creator.ID, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if emailed {
		ds, ok := database.AsCapability[database.InviteDeliveryStore](store)
		if !ok {
			t.Fatal("store lacks InviteDeliveryStore")
		}
		if _, err := ds.MarkInviteEmailSent(token, inv.Email, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
}

// TestConfigGET_NeverReturnsInviteSecrets drives the real GET /api/v1/config.
func TestConfigGET_NeverReturnsInviteSecrets(t *testing.T) {
	srv, _ := setupUserHandlerServer(t)
	saved := config.Snapshot()
	t.Cleanup(func() { config.Mutate(func(c *config.Config) { *c = saved }) })
	secrets := []string{"smtp-pw-SENTINEL-41", "cf-token-SENTINEL-44", "mailer-SENTINEL@example.com"}
	config.Mutate(func(c *config.Config) {
		c.SMTPHost, c.SMTPFrom = "127.0.0.1", "books@example.com"
		c.SMTPPassword, c.CFPolicyAPIToken, c.SMTPUsername = secrets[0], secrets[1], secrets[2]
	})
	for _, path := range []string{"/api/v1/config", "/api/v1/users/invites"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		srv.router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		for _, s := range secrets {
			if strings.Contains(w.Body.String(), s) {
				t.Fatalf("%s leaked an invite secret", path)
			}
		}
	}
}

func (f *fakeGuestPolicy) snapshot() (added, removed []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.emails...), append([]string(nil), f.removed...)
}

// The displacement hook writes an audit entry an admin can find, naming the
// accounts and never the address.
func TestRecordEmailDisplaced_WritesAnAuditEntry(t *testing.T) {
	db, err := pebble.Open("act.pebble", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc := activity.NewService(database.NewPebbleActivityStore(database.NewGatedDB(db)))
	s := &Server{activityService: svc}
	s.recordEmailDisplaced("new-user-1", []string{"squatter-1"}, "google")
	entries, _, err := svc.Query(context.Background(), database.ActivityFilter{Type: "auth_email_displaced", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Tier != "audit" || !strings.Contains(entries[0].Summary, "new-user-1") {
		t.Fatalf("entries = %+v", entries)
	}
	// Stored as JSON, so the list reads back as []any.
	if got := fmt.Sprint(entries[0].Details["displaced_user_ids"]); got != "[squatter-1]" {
		t.Fatalf("displaced_user_ids = %s", got)
	}
	(&Server{}).recordEmailDisplaced("x", nil, "google") // no activity service: no panic
}

// Invitation email on without the Cloudflare guest-policy sync is the dead end
// the startup warning names.
func TestGuestAccessDeadEnd(t *testing.T) {
	mail := config.Config{SMTPHost: "192.0.2.25", SMTPFrom: "invites@example.test"}
	sync := config.Config{CFAccountID: "acct", CFGuestsPolicyID: "pol", CFPolicyAPIToken: "tok"}
	both := mail
	both.CFAccountID, both.CFGuestsPolicyID, both.CFPolicyAPIToken = sync.CFAccountID, sync.CFGuestsPolicyID, sync.CFPolicyAPIToken
	for name, tc := range map[string]struct {
		c    config.Config
		want bool
	}{
		"mail without sync":   {mail, true},
		"mail with sync":      {both, false},
		"neither":             {config.Config{}, false},
		"sync without mail":   {sync, false},
		"partial sync (mail)": {config.Config{SMTPHost: mail.SMTPHost, SMTPFrom: mail.SMTPFrom, CFAccountID: "acct"}, true},
	} {
		if got := guestAccessDeadEnd(tc.c); got != tc.want {
			t.Errorf("%s: guestAccessDeadEnd = %v, want %v", name, got, tc.want)
		}
	}
}

// The invite flow's sender dials its operator-configured relay as written
// (mail.PlainDial): a sender with no dial refuses, so this pins that the
// configured relay is still reached after the unguarded default was removed.
func TestInviteMailSender_DialsTheConfiguredRelay(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close() // not an SMTP server: the send fails after the dial
		}
	}()
	saved := config.Snapshot()
	t.Cleanup(func() { config.Mutate(func(c *config.Config) { *c = saved }) })
	config.Mutate(func(c *config.Config) {
		c.SMTPHost, c.SMTPPort, c.SMTPFrom = "127.0.0.1", ln.Addr().(*net.TCPAddr).Port, "books@example.com"
	})
	sender := (&Server{}).inviteMailSender()
	if sender == nil {
		t.Fatal("invite mail is configured but no sender was built")
	}
	err = sender.Send(context.Background(), imail.Message{To: "jim@example.com", Subject: "Hello", Text: "Hello"})
	if err == nil {
		t.Fatal("the send succeeded against a listener that speaks no SMTP")
	}
	if errors.Is(err, integrations.ErrNoEgressGuard) {
		t.Fatalf("the invite sender refused to dial its configured relay: %v", err)
	}
	if n := accepted.Load(); n != 1 {
		t.Fatalf("the relay accepted %d connections, want 1", n)
	}
}
