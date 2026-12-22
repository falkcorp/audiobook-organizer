// file: internal/server/raw_response_controller.go
// guid: f803dd59-8b66-4f44-9dd7-a6c9a1ac4641

package server

import (
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/gin-gonic/gin"
)

var bodyReadLog = logger.New("server.body-read")

// rawResponseControllerKey is the gin context key under which
// captureRawResponseController stores the request's *http.ResponseController.
const rawResponseControllerKey = "server.rawResponseController"

// captureRawResponseController stores an http.ResponseController for the
// writer as it is when this middleware runs. It must be installed BEFORE any
// middleware that replaces c.Writer with a wrapper lacking Unwrap: HEAD's gin
// gzip middleware did, and a ResponseController built on its writer cannot
// set connection deadlines (http.ErrNotSupported), which silently disabled
// the body read deadline (password login) for every client
// sending Accept-Encoding: gzip (every browser). Since R1-17 compression is
// core's stage 9, outside the engine, whose writers implement Unwrap.
func captureRawResponseController() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(rawResponseControllerKey, http.NewResponseController(c.Writer))
		c.Next()
	}
}

// bodyDeadlineUnsupported warns once that no body read deadline could be set.
var bodyDeadlineUnsupported sync.Once

// setBodyReadDeadline sets a read deadline d from now on the request's
// connection and returns the function that clears it again. It uses the
// controller captureRawResponseController stored before any writer wrapper,
// falling back to one built on c.Writer. The server has no ReadTimeout, so
// the connection's read deadline is zero while a handler runs; clearing
// restores exactly that, and the next request on a keep-alive connection is
// unaffected. When the deadline still cannot be set (http.ErrNotSupported:
// an HTTP/2 stream without support, a test recorder, or the capture
// middleware missing), the read is unbounded in time, as before (the 4 KiB
// cap still applies), and that is logged once at Warn.
func setBodyReadDeadline(c *gin.Context, d time.Duration) (restore func()) {
	rc, _ := c.Value(rawResponseControllerKey).(*http.ResponseController)
	if rc == nil {
		rc = http.NewResponseController(c.Writer)
	}
	if err := rc.SetReadDeadline(time.Now().Add(d)); err != nil {
		if errors.Is(err, http.ErrNotSupported) {
			bodyDeadlineUnsupported.Do(func() {
				bodyReadLog.Warn("body read: the connection does not support read deadlines, so the body read is bounded only in size; check that captureRawResponseController runs before any response-writer wrapper")
			})
		} else {
			bodyReadLog.Debug("body read: could not set a body read deadline: %v", err)
		}
		return func() {}
	}
	return func() { _ = rc.SetReadDeadline(time.Time{}) }
}
