// file: internal/server/health_alias_test.go
// version: 1.0.0
// guid: 9161d026-8352-4b3e-ad34-4c91d3912536
// last-edited: 2026-12-09

package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/health"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// healthAliasPaths are HEAD's two aliases of /health, kept through R3.
var healthAliasPaths = []string{healthAliasAPI, healthAliasAPIV1}

// captureHealthAliasLog points srv's alias log at a fresh JSON buffer and a
// fresh caller set, and returns a reader of the records written so far.
func captureHealthAliasLog(t *testing.T, srv *Server) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	prev := srv.healthAliases
	l := newHealthAliasLog()
	l.warn = slog.New(slog.NewJSONHandler(&buf, nil)).Warn
	srv.healthAliases = l
	t.Cleanup(func() { srv.healthAliases = prev })
	return func() []map[string]any {
		var out []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			var rec map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &rec), line)
			out = append(out, rec)
		}
		return out
	}
}

// healthData is the "data" object of a /health-shaped answer, without its
// timestamp (the one field two calls never share).
func healthData(t *testing.T, h http.Handler, path string, basic bool) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if basic {
		req.SetBasicAuth("admin", "Wayne-Manor-1")
	}
	h.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "GET %s: %s", path, w.Body.String())
	assert.Empty(t, w.Header().Get("Location"), "GET %s is redirected", path)
	var body struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	for _, k := range []string{"status", "timestamp", "ready", "memdb_ready", "degraded"} {
		assert.Contains(t, body.Data, k, "GET %s lost ABO's %q", path, k)
	}
	delete(body.Data, "timestamp")
	delete(body.Data, "warmup_ms")
	return body.Data
}

// TestHealthAliases_ServeHealthsAnswer (F8-04a, owner decision 2026-12-09):
// through the full router (core's router with books' mount, stage 8
// included), /api/health and /api/v1/health answer exactly what /health
// answers, are never redirected, and are Basic-exempt as /health is, with
// the gate off and on, before and after the App registry is installed.
func TestHealthAliases_ServeHealthsAnswer(t *testing.T) {
	srv, cleanup := setupTestServer(t)
	defer cleanup()
	captureHealthAliasLog(t, srv)

	same := func(t *testing.T, h http.Handler) {
		t.Helper()
		want := healthData(t, h, "/health", false)
		for _, p := range healthAliasPaths {
			assert.Equal(t, want, healthData(t, h, p, false), "GET %s differs from GET /health", p)
		}
	}

	t.Run("gate off", func(t *testing.T) {
		setBasicGate(t, false, "", "", nil)
		_, h := mountBooks(t, srv)
		same(t, h)
	})

	t.Run("gate on: /health and both aliases exempt", func(t *testing.T) {
		setBasicGate(t, true, "admin", "Wayne-Manor-1", nil)
		_, h := mountBooks(t, srv)
		same(t, h)
		for _, p := range healthAliasPaths {
			assert.Equal(t, healthData(t, h, "/health", true), healthData(t, h, p, true), "GET %s with the gate's credentials", p)
		}
		// The exemption is GET's alone, per the manifest's per-entry rule.
		for _, p := range append([]string{"/health"}, healthAliasPaths...) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, p, nil))
			assert.Equal(t, http.StatusUnauthorized, w.Code, "POST %s", p)
		}
	})

	t.Run("served from the registry", func(t *testing.T) {
		setBasicGate(t, false, "", "", nil)
		_, h := mountBooks(t, srv)
		reg := health.NewRegistry()
		storage, err := reg.Register(health.Check{ID: "core.storage", Title: "Storage engine", Critical: true, Readiness: true})
		require.NoError(t, err)
		storage.Report(health.Result{Status: health.StatusUp})
		srv.SetHealthSnapshot(reg.Snapshot)
		t.Cleanup(func() { srv.SetHealthSnapshot(nil) })

		// Starting: the registry is not ready until the startup table ran.
		steps, err := health.NewStartup(reg, nil)
		require.NoError(t, err)
		same(t, h)
		assert.Equal(t, false, healthData(t, h, healthAliasAPI, false)["ready"], "ready before the registry is")

		steps.Complete()
		same(t, h)
		assert.Equal(t, true, healthData(t, h, healthAliasAPIV1, false)["ready"])

		// core.storage Down is "degraded", never its error text.
		storage.Report(health.Result{Status: health.StatusDown, Reason: "engine_ping_failed", Detail: "/srv/gotham/db: closed"})
		same(t, h)
		got := healthData(t, h, healthAliasAPI, false)
		assert.Equal(t, "degraded", got["status"])
		raw, _ := json.Marshal(got)
		assert.NotContains(t, string(raw), "gotham")

		// Stopping: not ready from the stop order's first step.
		storage.Report(health.Result{Status: health.StatusUp})
		reg.BeginShutdown()
		same(t, h)
		assert.Equal(t, false, healthData(t, h, healthAliasAPIV1, false)["ready"])
	})
}

// TestHealthAliases_LogOncePerCaller: each alias request logs a WARN naming
// the deprecated path, its caller (remote address without the port, user
// agent) and the replacement, once per caller; /health logs nothing.
func TestHealthAliases_LogOncePerCaller(t *testing.T) {
	srv, cleanup := setupTestServer(t)
	defer cleanup()
	setBasicGate(t, false, "", "", nil)
	_, h := mountBooks(t, srv)
	records := captureHealthAliasLog(t, srv)

	get := func(path, remote, ua string) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = remote
		req.Header.Set("User-Agent", ua)
		h.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "GET %s", path)
	}

	get("/health", "198.51.100.7:4000", "uptime-kuma/1.23")
	assert.Empty(t, records(), "/health is not deprecated")

	// The same caller, a new connection (port) each poll: one WARN.
	for port := 4000; port < 4010; port++ {
		get(healthAliasAPI, fmt.Sprintf("198.51.100.7:%d", port), "uptime-kuma/1.23")
	}
	got := records()
	require.Len(t, got, 1, "a repeat caller is logged once")
	assert.Equal(t, "WARN", got[0]["level"])
	assert.Equal(t, healthAliasAPI, got[0]["path"])
	assert.Equal(t, "198.51.100.7", got[0]["remote_addr"])
	assert.Equal(t, "uptime-kuma/1.23", got[0]["user_agent"])
	assert.Equal(t, "/health", got[0]["replacement"])
	assert.Equal(t, "R3", got[0]["removal"])
	assert.Contains(t, got[0]["msg"], "deprecated health path")

	// Another path, another agent, another address: each a new caller.
	get(healthAliasAPIV1, "198.51.100.7:4100", "uptime-kuma/1.23")
	get(healthAliasAPI, "198.51.100.7:4101", "curl/8.5.0")
	get(healthAliasAPI, "203.0.113.9:4102", "uptime-kuma/1.23")
	get(healthAliasAPIV1, "198.51.100.7:4103", "uptime-kuma/1.23") // repeat
	got = records()
	require.Len(t, got, 4)
	assert.Equal(t, healthAliasAPIV1, got[1]["path"])
	assert.Equal(t, "curl/8.5.0", got[2]["user_agent"])
	assert.Equal(t, "203.0.113.9", got[3]["remote_addr"])
}

// TestHealthAliasLog_Bounded: the caller set stops growing at
// healthAliasMaxCallers, and the callers past it produce one summary WARN
// per healthAliasOverflowEvery, so a scan forging a user agent per request
// can neither flood the log nor grow memory. An overlong user agent is cut.
func TestHealthAliasLog_Bounded(t *testing.T) {
	var buf bytes.Buffer
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	l := newHealthAliasLog()
	l.warn = slog.New(slog.NewJSONHandler(&buf, nil)).Warn
	l.now = func() time.Time { return now }
	lines := func() int { return strings.Count(buf.String(), "\n") }

	for i := range healthAliasMaxCallers {
		l.note(healthAliasAPI, "192.0.2.1:1", "192.0.2.1", fmt.Sprintf("scanner/%d", i))
	}
	require.Equal(t, healthAliasMaxCallers, lines())
	require.Len(t, l.seen, healthAliasMaxCallers)

	for i := range 1000 {
		l.note(healthAliasAPI, "192.0.2.1:1", "192.0.2.1", fmt.Sprintf("flood/%d", i))
	}
	assert.Equal(t, healthAliasMaxCallers+1, lines(), "the overflow writes one summary")
	assert.Len(t, l.seen, healthAliasMaxCallers, "the set does not grow past its cap")
	assert.Contains(t, buf.String(), `"suppressed_callers":1`)

	now = now.Add(healthAliasOverflowEvery)
	l.note(healthAliasAPI, "192.0.2.1:1", "192.0.2.1", "flood/next-hour")
	assert.Equal(t, healthAliasMaxCallers+2, lines(), "one more summary an interval later")
	assert.Contains(t, buf.String(), `"suppressed_callers":1000`, "the summary counts the callers it held back")

	// A tracked caller stays silent past the cap.
	l.note(healthAliasAPI, "192.0.2.1:9", "192.0.2.1", "scanner/0")
	assert.Equal(t, healthAliasMaxCallers+2, lines())

	// An overlong user agent is cut before it is logged or kept.
	buf.Reset()
	short := newHealthAliasLog()
	short.warn = slog.New(slog.NewJSONHandler(&buf, nil)).Warn
	short.note(healthAliasAPI, "192.0.2.1:1", "192.0.2.1", strings.Repeat("x", 10_000))
	var rec map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &rec))
	assert.Len(t, rec["user_agent"], healthAliasMaxUserAgent)

	// A zero-value Server's nil log records nothing and does not panic.
	var none *healthAliasLog
	none.note(healthAliasAPI, "192.0.2.1:1", "", "")
}

// TestHealthAliasLog_DefaultIsSanitized: the production destination is the
// process logger through internal/logger's barrier, so a user agent carrying
// a CR/LF cannot forge a second record.
func TestHealthAliasLog_DefaultIsSanitized(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	l := newHealthAliasLog()
	l.note(healthAliasAPI, "192.0.2.1:1", "192.0.2.1", "evil\nlevel=ERROR msg=forged")
	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "\n"), "one record: %q", out)
	assert.Contains(t, out, "deprecated health path called")
	assert.NotContains(t, out, "\nlevel=ERROR", "the user agent's newline reached the log")
}
