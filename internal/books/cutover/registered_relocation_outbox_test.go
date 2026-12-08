// file: internal/books/cutover/registered_relocation_outbox_test.go
// version: 1.0.0
// guid: 3c9e7a52-1d84-4b60-a2f5-7e0b6d4c9a18
// last-edited: 2026-12-08

package cutover_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
)

// TestRegisteredHarness_RelocationFollowUpIsWiredOnTheBootedModule (F6-03): the
// durable relocation follow-up is one unit, the consumer that starts
// books.deluge.path-update and the staging that feeds it, wired only with the
// identity and tasks flips (books' relocationFollowUpOn). Both are on for good,
// so on the registered build books lists the consumer, Register installed the
// relocation outbox before the store took writes, and an organized copy
// (CreateBookWithRelocation, the single-book organize request's write) leaves a
// message for the consumer. Only a booted module can show that Register did;
// the store's own tests prove the staging with an outbox they install.
//
// Nothing else stages: a create, and a path change of a stored book (the
// organize-in-place, repair, scanner and version-swap writers), leave nothing,
// as those writers moved no torrent at base. The harness runs core's executor
// (the tasks flip), so the relay may sequence and deliver the copy's message
// before the cell looks: a message is seen as backlog on the consumer or as the
// books.deluge.path-update run its delivery started. Delivery itself is
// TestRelocationFollowUpDurable's (internal/plugins/deluge).
func TestRegisteredHarness_RelocationFollowUpIsWiredOnTheBootedModule(t *testing.T) {
	h := bootRegistered(t, registeredConfig{})
	admin := h.Principal("key:admin:every")
	if admin == nil {
		t.Fatal("the harness has no admin key")
	}
	backlog := func() int {
		t.Helper()
		res := h.MustDo(t, admin, "GET", "/api/core/v1/outbox/consumers", nil)
		var body struct {
			Items []struct {
				Topic    string `json:"topic"`
				Pending  int    `json:"pending"`
				Retrying int    `json:"retrying"`
				Dead     int    `json:"dead"`
				Intake   int    `json:"intake_backlog"`
			} `json:"items"`
		}
		if err := json.Unmarshal(res.Body, &body); err != nil {
			t.Fatalf("outbox consumers: %v\n%s", err, res.Body)
		}
		for _, c := range body.Items {
			if c.Topic == store.BookRelocatedTopicName {
				return c.Pending + c.Retrying + c.Dead + c.Intake
			}
		}
		t.Fatalf("no consumer of %s in %s: the follow-up is not wired with both flips on", store.BookRelocatedTopicName, res.Body)
		return 0
	}
	pathUpdates := func() int {
		t.Helper()
		res := h.MustDo(t, admin, "GET", "/api/core/v1/runs?kind=books.deluge.path-update", nil)
		var body struct {
			Runs []json.RawMessage `json:"runs"`
		}
		if err := json.Unmarshal(res.Body, &body); err != nil {
			t.Fatalf("runs: %v\n%s", err, res.Body)
		}
		return len(body.Runs)
	}
	staged := func() int { return backlog() + pathUpdates() }

	s := store.GetGlobalStore()
	probe, ok := s.(interface{ RelocationOutboxInstalled() bool })
	if !ok {
		t.Fatalf("the booted store %T cannot report its relocation outbox", s)
	}
	if !probe.RelocationOutboxInstalled() {
		t.Fatal("Register did not install the relocation outbox: an organized copy would move no torrent")
	}
	b, err := s.CreateBook(&store.Book{Title: "Year One", FilePath: "/library/year-one/year-one.m4b", Format: "m4b"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateBook(b.ID, &store.Book{Title: b.Title, Format: "m4b", FilePath: "/library/batman/year-one/year-one.m4b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ModifyBook(b.ID, func(bk *store.Book) error { bk.FilePath = "/library/batman/year-one-2/year-one.m4b"; return nil }); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond) // a staged message would show by now
	if n := staged(); n != 0 {
		t.Fatalf("a create and path changes of a stored book left %d relocation message(s) or run(s), want 0: only a copy-organize stages", n)
	}
	copier, ok := s.(organizer.RelocatingCopyCreator)
	if !ok {
		t.Fatalf("the booted store %T cannot create a relocating copy", s)
	}
	if _, err := copier.CreateBookWithRelocation(&store.Book{Title: b.Title, Format: "m4b", FilePath: "/library/batman/year-one-copy/year-one.m4b"}, b.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for staged() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("an organized copy left no relocation message and started no path-update run: Register did not install the relocation outbox")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
