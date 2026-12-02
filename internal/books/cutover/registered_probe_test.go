// file: internal/books/cutover/registered_probe_test.go
// version: 0.1.0
// guid: 3b8e51c4-7d20-4f69-a1c3-95e0d46b2a78
// last-edited: 2026-12-02

package cutover_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The oracle's request/cancel/wait core (serveProbe) against handlers that
// misbehave in each way it must tell apart. The waits are short so a case that is
// meant to fail costs a fraction of a second, not the 20s the oracle gives a
// handler.

var testProbeWaits = probeWaits{
	noStatus:    400 * time.Millisecond,
	afterStatus: 30 * time.Millisecond,
	afterCancel: 300 * time.Millisecond,
}

// runServeProbe sends one GET to h through serveProbe and reports whether the
// handler's dump hook was called. Handlers that block are released at the end of
// the test, so none outlives it.
func runServeProbe(t *testing.T, h http.Handler) (rec *httptest.ResponseRecorder, dumped bool, err error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil).WithContext(ctx)
	rec, err = serveProbe(h, req, cancel, testProbeWaits, func() string {
		dumped = true
		return "dump"
	})
	return rec, dumped, err
}

func TestServeProbe_ReturnsAtOnce(t *testing.T) {
	rec, dumped, err := runServeProbe(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, "short")
	}))
	if err != nil || dumped {
		t.Fatalf("a handler that returns at once: err = %v, dumped = %v", err, dumped)
	}
	if rec.Code != http.StatusTeapot || rec.Body.String() != "short" {
		t.Fatalf("answer = %d %q, want 418 %q", rec.Code, rec.Body.String(), "short")
	}
}

// A handler that writes a status and then never returns is the hang the oracle
// exists to find. Mutant: this must stay an error however the waits are tuned.
func TestServeProbe_BlockedAfterStatusFails(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	_, dumped, err := runServeProbe(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		<-release
	}))
	if err == nil || !strings.Contains(err.Error(), "did not return after its request was cancelled") {
		t.Fatalf("err = %v, want the did-not-return error", err)
	}
	if !dumped {
		t.Error("the goroutine dump was not taken")
	}
}

// Mutant: a handler that ignores both the context and its write errors and
// keeps writing must fail too, not be waved through because it makes progress.
func TestServeProbe_WritesForeverIgnoringErrorsFails(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	_, _, err := runServeProbe(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for {
			select {
			case <-release:
				return
			default:
			}
			_, _ = w.Write([]byte("x"))
			time.Sleep(time.Millisecond)
		}
	}))
	if err == nil || !strings.Contains(err.Error(), "did not return after its request was cancelled") {
		t.Fatalf("err = %v, want the did-not-return error", err)
	}
}

// A handler that never writes a status is the other hang.
func TestServeProbe_NoStatusFails(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	_, dumped, err := runServeProbe(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	if err == nil || !strings.Contains(err.Error(), "no status within") {
		t.Fatalf("err = %v, want the no-status error", err)
	}
	if !dumped {
		t.Error("the goroutine dump was not taken")
	}
}

// The case the oracle hit: a large body encoded in many small writes by code that
// never looks at the context (promhttp's GET /metrics). It runs to the end on a
// recorder however long that takes; on a connection it stops at the first failed
// write. Here it would take 5000 writes of 1ms, over 16 times the wait after
// cancel, so it passes only because the writer fails once the request is
// cancelled.
func TestServeProbe_CancelFailsLaterWritesLikeAConnection(t *testing.T) {
	var writes atomic.Int64
	var sawGone atomic.Bool
	rec, dumped, err := runServeProbe(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for range 5000 {
			if _, err := w.Write([]byte("# a metric line\n")); err != nil {
				sawGone.Store(errors.Is(err, errClientGone))
				return
			}
			writes.Add(1)
			time.Sleep(time.Millisecond)
		}
	}))
	if err != nil || dumped {
		t.Fatalf("a handler that stops on a write error: err = %v, dumped = %v", err, dumped)
	}
	if !sawGone.Load() {
		t.Error("the handler's write after cancel did not fail with errClientGone")
	}
	if n := writes.Load(); n == 0 || n >= 5000 {
		t.Errorf("handler made %d writes, want some but not all 5000 (it should have stopped at the cancel)", n)
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 from the first write", rec.Code)
	}
}

// ResponseRecorder has its own WriteString; a handler that writes only through it
// (gin and io.WriteString both do) must still give the probe its status and have
// its writes fail once the request is cancelled.
func TestServeProbe_WriteStringOnlyHandler(t *testing.T) {
	var sawGone atomic.Bool
	rec, _, err := runServeProbe(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for range 5000 {
			if _, err := io.WriteString(w, "line\n"); err != nil {
				sawGone.Store(errors.Is(err, errClientGone))
				return
			}
			time.Sleep(time.Millisecond)
		}
	}))
	if err != nil {
		t.Fatalf("err = %v, want the handler to stop at its first failed write", err)
	}
	if !sawGone.Load() {
		t.Error("the handler's WriteString after cancel did not fail with errClientGone")
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 from the first WriteString", rec.Code)
	}
}
