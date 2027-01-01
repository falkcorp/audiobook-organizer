// file: internal/server/middleware/key_presented_test.go
// guid: 226979a9-818b-4052-887d-8354a2057e40

package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKeyPresented(t *testing.T) {
	bearer := func(v string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", v) }
	}
	cookie := func(name, v string) func(*http.Request) {
		return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: name, Value: v}) }
	}
	for name, tc := range map[string]struct {
		set  func(*http.Request)
		want bool
	}{
		"nothing":                    {func(*http.Request) {}, false},
		"a core key":                 {bearer("Bearer mck_x"), true},
		"an imported key":            {bearer("bearer  abk_x"), true},
		"a session bearer":           {bearer("Bearer mcs_x"), false},
		"an AI app's key":            {bearer("Bearer mcp_x"), true},
		"a bootstrap admin key":      {bearer("Bearer mca_x"), true},
		"the start-up key":           {bearer("Bearer mcr_x"), true},
		"a session token":            {bearer("Bearer mcs_x"), false},
		"another scheme":             {bearer("Basic mck_x"), false},
		"a core key in the cookie":   {cookie("__Host-session_id", "mck_x"), true},
		"an imported key, plain":     {cookie("session_id", "abk_x"), true},
		"a session cookie":           {cookie("__Host-session_id", "mcs_x"), false},
		"a key in some other cookie": {cookie("theme", "mck_x"), false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		tc.set(r)
		require.Equal(t, tc.want, KeyPresented(r), name)
	}
	require.False(t, KeyPresented(nil))
}
