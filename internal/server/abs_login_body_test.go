// file: internal/server/abs_login_body_test.go
// guid: 8c941562-36b4-4d5c-8b44-3d4ef2cdda87

package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func shortLoginBodyTimeout(t *testing.T) {
	t.Helper()
	saved := loginBodyReadTimeout
	loginBodyReadTimeout = 300 * time.Millisecond
	t.Cleanup(func() { loginBodyReadTimeout = saved })
}

// The body is read first, under a size cap, and the handler gets the bytes back
// from memory. Only POST /login is read: another route's body is untouched.
func TestABSLoginBody_ReadFirstAndHandedBack(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(absLoginBody)
	got, reached := "", false
	h := func(c *gin.Context) {
		reached = true
		b, _ := io.ReadAll(c.Request.Body)
		got = string(b)
		c.Status(http.StatusUnauthorized)
	}
	r.POST("/login", h)
	r.POST("/logout", h)
	post := func(path, body string, declare int64) int {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.ContentLength = declare
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	const ok = `{"username":"a","password":"b"}`
	require.Equal(t, http.StatusUnauthorized, post("/login", ok, int64(len(ok))))
	require.Equal(t, ok, got, "the handler reads what was sent")

	reached = false
	big := strings.Repeat("a", loginBodyLimit+1)
	require.Equal(t, http.StatusRequestEntityTooLarge, post("/login", big, -1), "an undeclared oversize body is cut at the cap")
	require.Equal(t, http.StatusRequestEntityTooLarge, post("/login", "x", loginBodyLimit+1), "a declared oversize body is refused before it is read")
	require.False(t, reached, "an oversize body never reaches the handler")

	atCap := strings.Repeat(" ", loginBodyLimit-len(ok)) + ok
	require.Equal(t, http.StatusUnauthorized, post("/login", atCap, int64(len(atCap))), "exactly at the cap is fine")
	require.Equal(t, http.StatusUnauthorized, post("/logout", big, int64(len(big))), "another route has no login cap")
	require.Equal(t, big, got)
}

// Through the real router (production middleware order): the refusals carry the
// shape the Audiobookshelf clients parse, exactly {"error": msg}, and a caller that
// opens a login and stalls its body is answered 408 within the deadline.
func TestABSLoginBody_RealRouterRefusals(t *testing.T) {
	shortLoginBodyTimeout(t)
	fx := budgetFixture(t)

	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(strings.Repeat("a", loginBodyLimit+1)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	fx.srv.router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	var got map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Equal(t, map[string]any{"error": "request body too large"}, got)

	srv := httptest.NewServer(fx.srv.router)
	t.Cleanup(srv.Close)
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	require.NoError(t, err)
	defer conn.Close()
	fmt.Fprintf(conn, "POST /login HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"us")
	start := time.Now()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err, "a stalled body must be answered, not left hanging")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, http.StatusRequestTimeout, resp.StatusCode)
	require.JSONEq(t, `{"error":"timed out reading the request body"}`, string(raw))
	require.Less(t, time.Since(start), 3*time.Second)
}
