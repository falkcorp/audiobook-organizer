// file: internal/server/abs_login_body.go
// guid: 94dba407-c93c-41af-b524-37a86c8fe489

package server

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/gin-gonic/gin"
)

// The Audiobookshelf-compatible POST /login reads its body here, under
// loginBodyLimit and a read deadline, before the handler: the server has no
// read timeout (uploads), so a caller that opened a login and stalled its body
// would otherwise hold a connection and a goroutine open. Refusals are in the
// ABS error shape ({"error": msg}), the one those clients parse.
//
// Password-guessing limits are not here. Core judges the password
// (coreauth.Compat.VerifyPassword) and applies its own login ceilings,
// per-source and per-account throttle there.

// loginBodyLimit caps a login body (the real one is a few hundred bytes).
const loginBodyLimit = 4 << 10

// loginBodyReadTimeout bounds how long absLoginBody waits for a login body. A
// variable so tests can shorten it.
var loginBodyReadTimeout = 5 * time.Second

// absLoginBody is the ABS group's middleware that applies readLoginBody to POST
// /login and passes every other request through.
func absLoginBody(c *gin.Context) {
	if c.Request.Method == http.MethodPost && c.FullPath() == "/login" && !readLoginBody(c) {
		return
	}
	c.Next()
}

// readLoginBody reads the request body under loginBodyLimit and
// loginBodyReadTimeout and puts a buffered copy back, so what the handler decodes
// is bytes already in memory. It answers and aborts itself when
// the body is too large (413), not delivered in time (408) or unreadable (400),
// and reports whether the request may go on.
func readLoginBody(c *gin.Context) bool {
	if c.Request.Body == nil || c.Request.Body == http.NoBody {
		return true
	}
	fail := func(status int, msg string) bool {
		// The body did not reach EOF, so the read deadline stays in force (it also
		// bounds the drain net/http does before answering). HTTP/1 closes the
		// connection after the answer; HTTP/2 and HTTP/3 reset just the stream.
		if c.Request.ProtoMajor == 1 {
			c.Header("Connection", "close")
		}
		c.AbortWithStatusJSON(status, gin.H{"error": msg})
		return false
	}
	if c.Request.ContentLength > loginBodyLimit {
		return fail(http.StatusRequestEntityTooLarge, "request body too large")
	}
	restore := setBodyReadDeadline(c, loginBodyReadTimeout)
	buf, err := io.ReadAll(io.LimitReader(c.Request.Body, loginBodyLimit+1))
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		return fail(http.StatusRequestTimeout, "timed out reading the request body")
	case err != nil:
		return fail(http.StatusBadRequest, "could not read the request body")
	case len(buf) > loginBodyLimit:
		return fail(http.StatusRequestEntityTooLarge, "request body too large")
	}
	restore() // EOF reached: a keep-alive connection's next request is unaffected
	c.Request.Body = io.NopCloser(bytes.NewReader(buf))
	return true
}
