// file: core/kernel/health_wire_test.go
// version: 1.0.0
// guid: ddcc8dff-6174-49a3-99cf-f5b3a1d695a4
// last-edited: 2026-12-08

package kernel

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/falkcorp/mediacore/httpapi"
)

// TestKernel_ReadyzThroughTheBoot (TODO-F8-03-BOOT-WIRING acceptance): on a
// real boot, /readyz answers 503 core.kernel:starting until Run completes the
// startup table, 200 once the kernel is ready, and 503 core.kernel:stopping
// already inside the listener's drain, with STOPPING=1 sent once before it.
func TestKernel_ReadyzThroughTheBoot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := &recorder{}
		c := supervised(t, rec, hooked("alfred", rec))
		c.StoragePath = tempStoragePath(t)
		var (
			mu         sync.Mutex
			atDrain    *httptest.ResponseRecorder
			stoppingAt int
		)
		var k *Kernel
		readyz := func() *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			k.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			return w
		}
		c.Listen = func(o httpapi.ListenOptions, _ http.Handler, _ *slog.Logger) (Server, error) {
			rec.add("listen:%s", o.Addr)
			return &drainProbeServer{fakeServer: fakeServer{rec: rec, stopped: make(chan struct{})}, onShutdown: func() {
				mu.Lock()
				defer mu.Unlock()
				atDrain = readyz()
				stoppingAt = len(rec.matching("stopping"))
			}}, nil
		}
		k = mustNew(t, c)
		if k.healthReg == nil {
			t.Fatal("the boot built no health registry")
		}
		if w := readyz(); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "core.kernel:starting") {
			t.Fatalf("/readyz before Run = %d %s, want 503 core.kernel:starting", w.Code, w.Body)
		}
		if w := httptest.NewRecorder(); true {
			k.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/livez", nil))
			if w.Code == http.StatusNotFound {
				t.Fatal("/livez is not mounted")
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := run(ctx, k)
		synctest.Wait()
		if w := readyz(); w.Code != http.StatusOK {
			t.Fatalf("/readyz once ready = %d %s, want 200", w.Code, w.Body)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run = %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if atDrain == nil || atDrain.Code != http.StatusServiceUnavailable || !strings.Contains(atDrain.Body.String(), "core.kernel:stopping") {
			t.Fatalf("/readyz inside the drain = %v, want 503 core.kernel:stopping", atDrain)
		}
		if stoppingAt != 1 {
			t.Errorf("STOPPING=1 sent %d times before the drain, want 1", stoppingAt)
		}
		if n := len(rec.matching("stopping")); n != 1 {
			t.Errorf("STOPPING=1 sent %d times in all, want 1", n)
		}
	})
}

// drainProbeServer is fakeServer that looks at the kernel from inside its
// drain, before it stops serving.
type drainProbeServer struct {
	fakeServer
	onShutdown func()
}

func (s *drainProbeServer) Shutdown(ctx context.Context) error {
	s.onShutdown()
	return s.fakeServer.Shutdown(ctx)
}
