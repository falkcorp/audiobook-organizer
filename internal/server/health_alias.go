// file: internal/server/health_alias.go
// version: 1.0.0
// guid: 45f2e650-1328-479f-bb47-fca965a7ed76
// last-edited: 2026-12-09

package server

import (
	"context"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// HEAD's two aliases of /health. F8-04a keeps them through R3 (owner
// decision, 2026-12-09) as deprecated aliases: each serves exactly /health's
// answer (an alias, not a redirect, so a monitor that cannot follow a
// redirect keeps working), is Basic-exempt as /health is, and logs a WARN
// naming the path once per caller so the remaining callers can be found and
// the aliases removed in R3.
const (
	healthAliasAPI   = "/api/health"
	healthAliasAPIV1 = "/api/v1/health"
)

// healthAliasMaxCallers bounds the distinct callers the deprecation log
// remembers. Past it, a new caller is not logged by name; a single summary
// WARN is written at most once per healthAliasOverflowEvery instead, so a
// scan with a forged user agent per request cannot flood the log or grow the
// set without bound.
const (
	healthAliasMaxCallers    = 256
	healthAliasOverflowEvery = time.Hour
	healthAliasMaxUserAgent  = 200
)

// healthAliasLog writes the deprecation WARN for the /health aliases, once per
// caller (path, remote address without its port, client IP and user agent).
// The zero value is not usable; see newHealthAliasLog.
type healthAliasLog struct {
	mu         sync.Mutex
	seen       map[string]struct{}
	overflowAt time.Time // the last overflow summary; zero: none written
	suppressed int       // callers not logged by name since the last summary
	now        func() time.Time
	// warn writes one WARN record (slog key/value args). newHealthAliasLog
	// sets it to logger.WarnCtx: the user agent and client IP are the
	// caller's to choose, so the record goes through the sanitizing barrier,
	// and through the process logger current at call time (the one installed
	// after setupRoutes). A test points it at its own handler.
	warn func(msg string, args ...any)
}

func newHealthAliasLog() *healthAliasLog {
	return &healthAliasLog{seen: make(map[string]struct{}), now: time.Now, warn: warnToProcessLog}
}

// warnToProcessLog is logger.WarnCtx with no request context: the alias log
// outlives the request that first names a caller.
func warnToProcessLog(msg string, args ...any) {
	logger.WarnCtx(context.Background(), msg, args...)
}

// note records one request to a deprecated alias and logs it if its caller is
// new. A nil log (a zero-value Server built by a test) records nothing.
func (l *healthAliasLog) note(path, remoteAddr, clientIP, userAgent string) {
	if l == nil {
		return
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h // the port changes per connection; the caller does not
	}
	if len(userAgent) > healthAliasMaxUserAgent {
		userAgent = userAgent[:healthAliasMaxUserAgent]
	}
	key := strings.Join([]string{path, host, clientIP, userAgent}, "\x00")

	l.mu.Lock()
	if _, ok := l.seen[key]; ok {
		l.mu.Unlock()
		return
	}
	if len(l.seen) >= healthAliasMaxCallers {
		l.suppressed++
		now := l.now()
		if !l.overflowAt.IsZero() && now.Sub(l.overflowAt) < healthAliasOverflowEvery {
			l.mu.Unlock()
			return
		}
		l.overflowAt = now
		n := l.suppressed
		l.suppressed = 0
		l.mu.Unlock()
		l.warn("deprecated health path: more callers than the log tracks; use /health",
			"tracked_callers", healthAliasMaxCallers, "suppressed_callers", n, "removal", "R3")
		return
	}
	l.seen[key] = struct{}{}
	l.mu.Unlock()
	l.warn("deprecated health path called; switch this caller to /health",
		"path", path, "remote_addr", host, "client_ip", clientIP, "user_agent", userAgent,
		"replacement", "/health", "removal", "R3")
}

// healthAliasHandler serves a deprecated alias: the deprecation log, then
// exactly /health's handler.
func (s *Server) healthAliasHandler(path string) gin.HandlerFunc {
	return func(c *gin.Context) {
		s.healthAliases.note(path, c.Request.RemoteAddr, c.ClientIP(), c.Request.UserAgent())
		s.systemHandler.HealthCheck(c)
	}
}

// healthAliasPath reports an unversioned /api path whose first segment is
// "health" (HEAD's exclusion was the same prefix test). legacyAPIRedirect
// leaves it alone: /api/health is served as an alias, not redirected to
// /api/v1/health.
func healthAliasPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/")
	return ok && strings.HasPrefix(rest, "health")
}
