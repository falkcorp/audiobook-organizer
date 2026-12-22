// file: internal/legacyoauth/oauth_test.go
// guid: 0b7e2c94-3a18-4d56-9f07-1a6c5b0e9d24

package legacyoauth

import (
	"testing"
)

func TestIsEmailAllowed(t *testing.T) {
	c := New(Config{AllowedEmails: []string{"Owner@Example.com", " family@example.com "}})
	cases := []struct {
		email string
		want  bool
	}{
		{"owner@example.com", true},           // case-insensitive
		{"OWNER@EXAMPLE.COM", true},           // case-insensitive
		{"family@example.com", true},          // trimmed on load
		{"stranger@example.com", false},       // not on list
		{"", false},                           // empty denied
		{"owner@example.com.evil.com", false}, // no substring match
	}
	for _, tc := range cases {
		if got := c.IsEmailAllowed(tc.email); got != tc.want {
			t.Errorf("IsEmailAllowed(%q)=%v, want %v", tc.email, got, tc.want)
		}
	}
}

func TestIsEmailAllowed_EmptyListDeniesEveryone(t *testing.T) {
	c := New(Config{AllowedEmails: nil})
	if c.IsEmailAllowed("anyone@example.com") {
		t.Error("empty allowlist must deny everyone (fail-closed)")
	}
}
