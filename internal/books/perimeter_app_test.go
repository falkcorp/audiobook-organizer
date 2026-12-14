// file: internal/books/perimeter_app_test.go
// guid: d50ddd31-9468-4c34-9994-a64e31f28a71

package books

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPerimeter_ThroughTheRunningApp (R1-15 review m5, reworked for R1-17):
// the cases run through what serve listens with: the App running, its
// listener opened by books' R1Listen, so the shim wraps app.Handler(), core's
// router with its stages 0-11 and books' legacy mount. The cases are the
// kinds core answers itself (the /api redirect, the legacy-shape 404, core's
// group) with gzip and a same origin, the case review m5 found different,
// plus a routed one.
//
// Since R1-17 the gin engine on its own has no perimeter, so it is HEAD's
// reference for the status and the body only. The perimeter headers are
// checked against what HEAD's compressionMiddleware and CORS middleware sent
// (review m5's findings): the /api redirect's 301 and a routed answer are
// gzipped with Vary: Origin, Accept-Encoding; an error status is sent
// uncompressed with no Vary at all, CORS's Origin included. internal/server's
// TestPerimeter_ParityWithHEAD diffs the other headers against HEAD's frozen
// perimeter. The CSP and Reporting-Endpoints are books' stage 5 values, which
// only this test sees wired through books' module.
func TestPerimeter_ThroughTheRunningApp(t *testing.T) {
	r := runComposed(t)
	c, addr := r.composed, r.addr

	client := &http.Client{
		// The client must not ask for or undo the compression itself.
		Transport:     &http.Transport{DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       10 * time.Second,
	}
	t.Cleanup(client.CloseIdleConnections)
	legacyCSP, _, _ := c.srv.LegacyPerimeter()
	// The routed case compares /health from the reference handler with the
	// live answer, and the store's warmup can finish between the two requests
	// (ready, memdb_ready and degraded flip). Wait for warmup first so both
	// requests see the same state.
	require.Eventually(t, func() bool {
		w := httptest.NewRecorder()
		hreq := httptest.NewRequest(http.MethodGet, "/health", nil)
		hreq.Host = "gotham.example"
		hreq.RemoteAddr = "127.0.0.1:41000"
		c.srv.LegacyHandler().ServeHTTP(w, hreq)
		return strings.Contains(w.Body.String(), `"memdb_ready":true`)
	}, 30*time.Second, 20*time.Millisecond, "memdb warmup never finished")
	const origin = "https://gotham.example"
	gzipSame := map[string]string{"Accept-Encoding": "gzip", "Origin": origin}
	for _, tc := range []struct {
		name, path string
		header     map[string]string
		coreBody   bool     // core's own problem body: compare the status only
		gzip       bool     // the answer is gzipped
		vary       []string // the answer's Vary values, nil for none
		volatile   []string // dotted JSON paths that differ per request, removed before the bodies are compared
	}{
		{name: "/api redirect, gzip, same origin", path: "/api/audiobooks?batman=1", header: gzipSame,
			gzip: true, vary: []string{"Origin", "Accept-Encoding"}},
		{name: "/api redirect", path: "/api/audiobooks"},
		{name: "legacy 404, gzip, same origin", path: "/api/v1/riddler-unrouted", header: gzipSame},
		{name: "core group, gzip, same origin", path: "/api/core/v1/riddler", header: gzipSame, coreBody: true},
		{name: "routed, gzip, same origin", path: "/health", header: gzipSame,
			gzip: true, vary: []string{"Origin", "Accept-Encoding"},
			// /health answers in httputil's {"data": {...}} envelope and stamps
			// the second it answered in (data.timestamp); the two requests can
			// straddle a second boundary. Warmup has finished (see above), so
			// every other field is compared exactly.
			volatile: []string{"data.timestamp"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hreq := httptest.NewRequest(http.MethodGet, tc.path, nil)
			hreq.Host = "gotham.example"
			hreq.RemoteAddr = "127.0.0.1:41000"
			req, err := http.NewRequest(http.MethodGet, "http://"+addr.String()+tc.path, nil)
			require.NoError(t, err)
			req.Host = "gotham.example"
			for k, v := range tc.header {
				hreq.Header.Set(k, v)
				req.Header.Set(k, v)
			}
			hw := httptest.NewRecorder()
			c.srv.LegacyHandler().ServeHTTP(hw, hreq)
			resp, err := client.Do(req)
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, resp.Body.Close())
			require.NoError(t, err)

			assert.Equal(t, hw.Code, resp.StatusCode, "status")
			if !tc.coreBody {
				want := readableBody(hw.Result().Header, hw.Body.Bytes())
				if tc.gzip {
					want = "gzip: " + want
				}
				got := readableBody(resp.Header, body)
				if len(tc.volatile) > 0 {
					want, got = withoutFields(t, want, tc.volatile), withoutFields(t, got, tc.volatile)
				}
				assert.Equal(t, want, got, "body")
				assert.Equal(t, hw.Result().Header.Get("Content-Type"), resp.Header.Get("Content-Type"), "Content-Type")
				assert.Equal(t, hw.Result().Header.Get("Location"), resp.Header.Get("Location"), "Location")
			}
			wantEncoding := ""
			if tc.gzip {
				wantEncoding = "gzip"
			}
			assert.Equal(t, wantEncoding, resp.Header.Get("Content-Encoding"), "Content-Encoding")
			assert.Equal(t, tc.vary, resp.Header.Values("Vary"), "Vary")
			if tc.header["Origin"] != "" {
				assert.Equal(t, origin, resp.Header.Get("Access-Control-Allow-Origin"), "CORS")
			}
			// Core's stages wrote the rest of the perimeter on this answer.
			assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"), "security headers")
			assert.Equal(t, "dev", resp.Header.Get("X-App-Build"), "X-App-Build")
			if tc.coreBody {
				// Core owns /api/core/: its default policy, no report URL.
				assert.Equal(t, "default-src 'none'; frame-ancestors 'self'", resp.Header.Get("Content-Security-Policy"), "CSP")
				assert.Empty(t, resp.Header.Get("Reporting-Endpoints"), "Reporting-Endpoints")
			} else {
				// Books' stage 5 values (module.go's MountLegacy: DefaultCSP
				// and CSPReport from LegacyPerimeter) on the mount's answers.
				assert.Equal(t, legacyCSP(req), resp.Header.Get("Content-Security-Policy"), "CSP")
				assert.Equal(t, `csp="/api/v1/csp-report"`, resp.Header.Get("Reporting-Endpoints"), "Reporting-Endpoints")
			}
		})
	}
}

// withoutFields removes the named JSON fields from a readableBody string
// (optionally "gzip: "-prefixed) and re-encodes the rest with sorted keys, so
// two answers that differ only in those per-request fields compare equal. A
// field is a dotted path from the top-level object ("data.timestamp" is the
// timestamp inside the data envelope). The path's parents must exist as JSON
// objects, so a typo or a body without the envelope fails the test instead of
// silently removing nothing; the last element may be absent (a field an answer
// carries only sometimes).
func withoutFields(t *testing.T, readable string, fields []string) string {
	t.Helper()
	prefix := ""
	if rest, ok := strings.CutPrefix(readable, "gzip: "); ok {
		prefix, readable = "gzip: ", rest
	}
	var obj map[string]any
	require.NoError(t, json.Unmarshal([]byte(readable), &obj), "body is a JSON object: %s", readable)
	for _, f := range fields {
		parts := strings.Split(f, ".")
		parent := obj
		for _, p := range parts[:len(parts)-1] {
			child, ok := parent[p].(map[string]any)
			require.True(t, ok, "volatile field %q: %q is not a JSON object in %s", f, p, readable)
			parent = child
		}
		delete(parent, parts[len(parts)-1])
	}
	out, err := json.Marshal(obj)
	require.NoError(t, err)
	return prefix + string(out)
}

// readableBody is a response body as the parity check compares and prints
// it (internal/server's perimeter_shim_test.go has the same helper; the two
// test packages cannot share it). A gzip-encoded body is decompressed, so the
// check compares what a client reads (Content-Encoding and Vary are compared
// with the headers) and a failure shows the text that differs, not two dumps
// of compressed bytes. A body that is not a readable gzip stream, or is not
// printable text, is shown as its length and SHA-256.
func readableBody(h http.Header, b []byte) string {
	opaque := func(what string, b []byte) string {
		return fmt.Sprintf("<%s: %d bytes, sha256 %x>", what, len(b), sha256.Sum256(b))
	}
	prefix := ""
	if h.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return opaque("unreadable gzip ("+err.Error()+")", b)
		}
		plain, err := io.ReadAll(zr)
		if err != nil {
			return opaque("unreadable gzip ("+err.Error()+")", b)
		}
		b, prefix = plain, "gzip: "
	}
	if !utf8.Valid(b) || strings.ContainsFunc(string(b), func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t'
	}) {
		return opaque(prefix+"binary", b)
	}
	return prefix + string(b)
}

// TestStop_EventStreamsEndBeforeTheDrain (R1-15 review m7): an open event
// stream holds its connection busy, so the listener's graceful drain would
// wait on it until core.shutdown.http_drain (10s) ran out. The stop ends the
// streams first (R1Listener.Shutdown's pre-drain step: endStreamsOnShutdown
// for HEAD's streams). The tasks flip (F5-18 step 5) deleted the v2
// operations stream and the v3 ops stream, and the events flip (F6-03)
// deleted /api/events, so core's own stream, /api/core/v1/events, is the one
// left. It is ended by the realtime hub's Close, which the listener runs when
// its shutdown begins (httpapi.ListenOptions.OnShutdown). With the App
// running as serve runs it, each open stream must reach EOF well inside the
// drain once Run is cancelled.
func TestStop_EventStreamsEndBeforeTheDrain(t *testing.T) {
	r := runComposed(t)
	const drain = 10 * time.Second // core.shutdown.http_drain's default
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	t.Cleanup(client.CloseIdleConnections)

	type ended struct {
		path string
		at   time.Time
		err  error
	}
	paths := []string{"/api/core/v1/events"}
	done := make(chan ended, len(paths))
	for _, p := range paths {
		ctx, cancel := context.WithTimeout(context.Background(), 2*drain)
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+r.addr.String()+p, nil)
		require.NoError(t, err)
		req.Header.Set("Accept", "text/event-stream")
		resp, err := client.Do(req)
		require.NoError(t, err, "open %s", p)
		require.Equal(t, http.StatusOK, resp.StatusCode, "open %s", p)
		go func() {
			_, err := io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			done <- ended{path: p, at: time.Now(), err: err}
		}()
	}
	// The streams are open and idle: none may have ended yet.
	select {
	case e := <-done:
		t.Fatalf("%s ended before the stop: %v", e.path, e.err)
	case <-time.After(200 * time.Millisecond):
	}

	stopAt := time.Now()
	go func() { _ = r.stop() }()
	for range paths {
		select {
		case e := <-done:
			assert.NoError(t, e.err, "%s ended with an error rather than its end", e.path)
			if took := e.at.Sub(stopAt); took >= drain/2 {
				t.Errorf("%s ended %s after the stop began: the drain waited on it", e.path, took)
			}
		case <-time.After(2 * drain):
			t.Fatal("an event stream never ended")
		}
	}
	require.NoError(t, r.stop())
}
