// file: internal/server/login_throttle_key_test.go
// guid: 5a1f9c7e-62b8-4d03-9e4a-b7c2d8e1f063

package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	coreauth "github.com/falkcorp/mediacore/auth"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 192.0.2.0/24 is TEST-NET-1 (RFC 5737). The connector is a configured tunnel
// connector; the visitors are what Cloudflare would put in CF-Connecting-IP.
const (
	throttleTestConnector = "192.0.2.45"
	throttleTestOther     = "192.0.2.99"
)

func throttleKeyFor(t *testing.T, remote string, hdr map[string]string) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	req := httptest.NewRequest(http.MethodPost, "/login", nil)
	req.RemoteAddr = remote
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req
	return loginThrottleKey(c)
}

func TestLoginThrottleKey(t *testing.T) {
	setTunnelConnectors(t, throttleTestConnector)
	tests := []struct {
		name   string
		remote string
		hdr    map[string]string
		want   string
	}{
		{"a visitor through a configured connector is keyed on its own address", throttleTestConnector + ":4000", map[string]string{"CF-Connecting-IP": "198.51.100.7"}, "198.51.100.7"},
		{"two visitors through one connector get two keys", throttleTestConnector + ":4001", map[string]string{"CF-Connecting-IP": "198.51.100.8"}, "198.51.100.8"},
		{"a connector request with no CF-Connecting-IP falls back to the connector", throttleTestConnector + ":4000", nil, throttleTestConnector},
		{"an unparseable CF-Connecting-IP is ignored", throttleTestConnector + ":4000", map[string]string{"CF-Connecting-IP": "not-an-ip"}, throttleTestConnector},
		{"a peer that is not a connector keeps its own address whatever it claims", throttleTestOther + ":4000", map[string]string{"CF-Connecting-IP": "198.51.100.7", "X-Forwarded-For": "198.51.100.7"}, throttleTestOther},
		{"a public IPv6 visitor is one key per /64", throttleTestConnector + ":4000", map[string]string{"CF-Connecting-IP": "2001:db8:1:2:aaaa:bbbb:cccc:dddd"}, "2001:db8:1:2::/64"},
		{"another address in that /64 shares the key", throttleTestConnector + ":4000", map[string]string{"CF-Connecting-IP": "2001:db8:1:2::1"}, "2001:db8:1:2::/64"},
		{"a zoned link-local peer is keyed, not empty like c.ClientIP()", "[fe80::1%en0]:4000", nil, "fe80::1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, throttleKeyFor(t, tt.remote, tt.hdr))
		})
	}
}

// One login asks several times; the answer is worked out once per request and
// cannot change under it.
func TestLoginThrottleKey_IsComputedOncePerRequest(t *testing.T) {
	setTunnelConnectors(t, throttleTestConnector)
	gin.SetMode(gin.TestMode)
	req := httptest.NewRequest(http.MethodPost, "/login", nil)
	req.RemoteAddr = throttleTestConnector + ":4000"
	req.Header.Set("CF-Connecting-IP", "198.51.100.7")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req
	require.Equal(t, "198.51.100.7", loginThrottleKey(c))
	req.Header.Set("CF-Connecting-IP", "198.51.100.8")
	require.Equal(t, "198.51.100.7", loginThrottleKey(c))
}

// Same pin for the Audiobookshelf-compatible /login, which has its own throttle
// and is wired separately (wire_abs_routes.go).
func TestABSLoginThrottle_RealRouterKeysVisitorsBehindAConnector(t *testing.T) {
	fx := setupCredGuardServerWith(t, func(c *config.Config) {
		c.TunnelConnectorAddrs = throttleTestConnector
		c.ABSAPIEnabled = true
		c.ABSJWTSecret = "synthetic-throttle-test-secret-0123456789abcdef"
	})
	// A name each, so no account reaches the throttle's progressive delay (a real
	// sleep): the per-visitor bucket is what is under test.
	n := 0
	post := func(visitor string) int {
		n++
		body, _ := json.Marshal(map[string]string{"username": fmt.Sprintf("nobody%d", n), "password": "wrong"})
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = throttleTestConnector + ":4000"
		req.Header.Set("CF-Connecting-IP", visitor)
		w := httptest.NewRecorder()
		fx.srv.router.ServeHTTP(w, req)
		return w.Code
	}
	first := post("198.51.100.7")
	require.Equal(t, http.StatusUnauthorized, first, "the ABS login route must be reachable and reject a bad password")
	for i := 1; i < coreauth.DefaultMaxFailuresPerSource; i++ {
		require.Equal(t, http.StatusUnauthorized, post("198.51.100.7"), "attempt %d", i)
	}
	require.Equal(t, http.StatusTooManyRequests, post("198.51.100.7"))
	require.Equal(t, http.StatusUnauthorized, post("198.51.100.8"),
		"the ABS login throttle must key on the visitor, not the connector")
}
