// file: core/kernel/journal_test.go
// guid: 1e6c3a8d-52f7-4b09-9d4e-8a7f2c61b0e5

package kernel

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/log"
	"github.com/falkcorp/mediacore/storage"
)

// journalConfig is a tasks-switch boot with the kernel's own log pipeline
// (no Config.Logger), so there is a Logging to tap.
func journalConfig(t *testing.T) Config {
	t.Helper()
	return Config{AppID: "gotham", LogOutput: new(bytes.Buffer), TasksBoot: true,
		StoragePath: "/gotham/storage/main.pebble", StorageFS: storage.MemFS()}
}

// TestJournal_TapWritesWhatIsLoggedAfterStart: with the tasks switch on, the
// core services' start starts the journal tap (05-logging §4 step 2, F5-18
// step 8), so a record logged after it is in the journal, which the query
// route reads; one logged before is not. The tap's last batch is written at
// close, before the store closes.
func TestJournal_TapWritesWhatIsLoggedAfterStart(t *testing.T) {
	k, err := newK(t, journalConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	if k.journal == nil || k.logging == nil {
		t.Fatalf("journal %v, logging %v: want both with the switch on and the kernel's own pipeline", k.journal != nil, k.logging != nil)
	}
	k.logging.Scope("core", "gotham").Info("before the tap: Arkham is quiet")
	if err := k.startCoreServices(t.Context()); err != nil {
		t.Fatal(err)
	}
	if k.journal.tap.Load() == nil {
		t.Fatal("startCoreServices started no journal tap")
	}
	k.logging.Scope("core", "gotham").Warn("after the tap: the Joker escaped")
	query := func() []string {
		t.Helper()
		page, err := k.journal.store.Query(t.Context(), log.JournalQuery{MinLevel: log.LevelDebug, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range page.Records {
			out = append(out, r.Message)
		}
		return out
	}
	deadline := time.Now().Add(10 * time.Second)
	for !contains(query(), "after the tap: the Joker escaped") {
		if time.Now().After(deadline) {
			t.Fatalf("the record logged after the tap started is not in the journal: %q", query())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if contains(query(), "before the tap: Arkham is quiet") {
		t.Error("a record logged before the tap started was journaled")
	}
	// The last batch goes at close, while the store is open.
	k.logging.Scope("core", "gotham").Warn("at close: Gotham sleeps")
	if err := k.stopJournalTap(context.Background()); err != nil {
		t.Fatal(err)
	}
	// stopJournalTap discards the log tap's own queue, as log's stop does;
	// what reached the batcher is written. Either way the close is clean and
	// a second stop is a no-op.
	if err := k.stopJournalTap(context.Background()); err != nil {
		t.Fatalf("a second stop: %v", err)
	}
	if err := k.closeCore(context.Background(), time.Now().Add(defaultShutdownBudget)); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestJournal_OffWithoutTheSwitch: without the tasks switch there is no
// journal (no prune kind would bound it), so no tap and no route.
func TestJournal_OffWithoutTheSwitch(t *testing.T) {
	c := journalConfig(t)
	c.TasksBoot = false
	k := mustNew(t, c)
	if err := k.startCoreServices(t.Context()); err != nil {
		t.Fatal(err)
	}
	if k.journal != nil {
		t.Fatal("a journal was built with the tasks switch off")
	}
}

func contains(s []string, v string) bool {
	return slices.Contains(s, v)
}

// TestJournal_LogRouteServedAnswers: the mounted system-log route behind the
// real stages: an admin reads it; no credential, a session without
// core:system.manage and the auth-disabled principal are refused.
func TestJournal_LogRouteServedAnswers(t *testing.T) {
	const logs = "/api/core/v1/system/logs"
	check := func(name string, rec *httptest.ResponseRecorder, want int, code string) {
		t.Helper()
		if rec.Code != want || !strings.Contains(rec.Body.String(), code) {
			t.Errorf("%s = %d %s, want %d %s", name, rec.Code, rec.Body, want, code)
		}
	}

	h, c, _ := mountConfig(t, true)
	c.TasksBoot = true
	k := h.mustBoot(c)
	fx := &mountFx{k: k, h: k.Handler()}
	_, admin := fx.user(t, "u-lucius", "admin")
	_, viewer := fx.user(t, "u-grayson", "viewer")
	check("admin", fx.do(http.MethodGet, logs, withCookie(admin)), http.StatusOK, `"items"`)
	check("viewer", fx.do(http.MethodGet, logs, withCookie(viewer)), http.StatusForbidden, "permission_denied")
	check("no credential", fx.do(http.MethodGet, logs, nil), http.StatusUnauthorized, "authentication_required")

	hOff, cOff := offConfig(t, offPosture{listen: "127.0.0.1:0"})
	cOff.TasksBoot = true
	off := &mountFx{h: hOff.mustBoot(cOff).Handler()}
	check("authentication off", off.do(http.MethodGet, logs, nil), http.StatusForbidden, "interactive_required")
}
