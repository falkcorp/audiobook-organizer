// file: internal/books/cutover/registered_probe_test.go
// version: 0.1.1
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
// misbehave in each way it must tell apart.
//
// These tests run in every -race shard, on the same starved runners the oracle
// flaked on, so each case gets waits that cannot fail it by being short.
//
// Every wait that a case does not exist to exceed is generous, because a wait
// that is long costs nothing when the handler is quick. Only the wait a case
// must run out is short, so the case is quick too:
//   - noStatusFast, for the one case that must see no status (NoStatusFails);
//   - hangAfterStatus, afterCancel short, for the cases whose handler must
//     outlast the cancel (BlockedAfterStatusFails, WritesForeverIgnoringErrorsFails);
//   - passSlow, afterStatus short, for the cases that need the cancel to come
//     (a handler that stops only on a failed write);
//   - returnsAtOnce, afterStatus long, for the case that must never be cancelled.

var (
	noStatusFast = probeWaits{
		noStatus:    400 * time.Millisecond,
		afterStatus: 30 * time.Millisecond,
		afterCancel: 300 * time.Millisecond,
	}
	hangAfterStatus = probeWaits{
		noStatus:    10 * time.Second,
		afterStatus: 30 * time.Millisecond,
		afterCancel: 300 * time.Millisecond,
	}
	passSlow = probeWaits{
		noStatus:    10 * time.Second,
		afterStatus: 30 * time.Millisecond,
		afterCancel: 10 * time.Second,
	}
	returnsAtOnce = probeWaits{
		noStatus:    10 * time.Second,
		afterStatus: 10 * time.Second,
		afterCancel: 10 * time.Second,
	}
)

// runServeProbe sends one GET to h through serveProbe with the given waits and
// reports whether the handler's dump hook was called. Handlers that block are
// released at the end of the test, so none outlives it.
func runServeProbe(t *testing.T, waits probeWaits, h http.Handler) (rec *httptest.ResponseRecorder, dumped bool, err error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil).WithContext(ctx)
	rec, err = serveProbe(h, req, cancel, waits, func() string {
		dumped = true
		return "dump"
	})
	return rec, dumped, err
}

func TestServeProbe_ReturnsAtOnce(t *testing.T) {
	rec, dumped, err := runServeProbe(t, returnsAtOnce, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
	_, dumped, err := runServeProbe(t, hangAfterStatus, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
	_, _, err := runServeProbe(t, hangAfterStatus, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
	_, dumped, err := runServeProbe(t, noStatusFast, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	if err == nil || !strings.Contains(err.Error(), "no status within") {
		t.Fatalf("err = %v, want the no-status error", err)
	}
	if !dumped {
		t.Error("the goroutine dump was not taken")
	}
}

// The case the oracle hit: a large body encoded in many small writes by code that
// never looks at the context (promhttp's GET /metrics). On a recorder it runs to
// the end however long that takes; on a connection it stops at the first failed
// write. The handler here never ends by itself (it stops only on a failed write,
// or when the test releases it), so it can pass only because the writer fails
// once the request is cancelled; with that failure removed it outlasts passSlow's
// afterCancel and the case fails.
func TestServeProbe_CancelFailsLaterWritesLikeAConnection(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var writes atomic.Int64
	var sawGone atomic.Bool
	rec, dumped, err := runServeProbe(t, passSlow, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for {
			select {
			case <-release:
				return
			default:
			}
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
	if writes.Load() == 0 {
		t.Error("the handler made no write before the cancel")
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 from the first write", rec.Code)
	}
}

// ResponseRecorder has its own WriteString; a handler that writes only through it
// (gin and io.WriteString both do) must still give the probe its status and have
// its writes fail once the request is cancelled. Like the case above it never ends
// by itself, so only the failed write stops it.
func TestServeProbe_WriteStringOnlyHandler(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var sawGone atomic.Bool
	rec, _, err := runServeProbe(t, passSlow, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for {
			select {
			case <-release:
				return
			default:
			}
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

// A problem writer may stall between WriteHeader and its one body Write (an
// encoder or a log call, on a starved runner). The probe must not take the header
// for a response that has begun and cancel the request while the body is still
// to come: the body's Write would fail, the recorder would hold a 401 with no
// body, and resultOf would read no code and call stage 13's refusal an
// admission. Mutant: with firstWrite.WriteHeader signalling for a problem
// document too, the stall (five times afterStatus) outlasts the timer and this
// fails with an empty body and Stage13Unobserved.
func TestServeProbe_ProblemWriterStallingBeforeBodyStillRefuses(t *testing.T) {
	const body = `{"type":"https://mediacore.dev/problems/authentication_required","title":"Unauthorized","status":401,"code":"authentication_required","request_id":""}` + "\n"
	rec, dumped, err := runServeProbe(t, passSlow, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnauthorized)
		time.Sleep(5 * passSlow.afterStatus)
		_, _ = io.WriteString(w, body)
	}))
	if err != nil || dumped {
		t.Fatalf("a problem writer that stalls before its body: err = %v, dumped = %v", err, dumped)
	}
	if rec.Body.String() != body {
		t.Fatalf("body = %q, want the whole problem document", rec.Body.String())
	}
	res := resultOf(rec, nil)
	if res.Stage13 != Stage13Refused || res.Code != "authentication_required" {
		t.Fatalf("verdict = stage13 %v code %q, want Stage13Refused authentication_required", res.Stage13, res.Code)
	}
}
