// file: internal/books/topics/core_publisher_test.go
// guid: 082bb36b-3802-4581-8de5-e230f70fffa9

package topics_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/mediacore/events"
	"github.com/falkcorp/mediacore/integrations/notify"
	"github.com/falkcorp/mediacore/storage"
)

// recordingNotify is a notify.Publisher that records every notification, or
// refuses each with err.
type recordingNotify struct {
	mu  sync.Mutex
	got []notify.Notification
	err error
}

func (r *recordingNotify) Publish(_ context.Context, b *storage.Batch, n notify.Notification) error {
	if b != nil {
		return errors.New("the publish sites hold no batch: want b == nil")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, n)
	return r.err
}

// TestCorePublisher_BusAndNotify: one announcement reaches a bus subscriber of
// the typed topic and is handed to notify once, with HEAD's Data keys as string
// fields and the book as the entity.
func TestCorePublisher_BusAndNotify(t *testing.T) {
	bus, err := events.NewBus(events.BusOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := bus.Declare(topics.Module, topics.Specs()...); err != nil {
		t.Fatal(err)
	}
	heard := make(chan topics.BookImportedV1, 1)
	if err := bus.Subscribe(topics.Module, events.On(topics.BookImported(), "books.test-import",
		func(_ context.Context, e events.Envelope[topics.BookImportedV1]) { heard <- e.Payload })); err != nil {
		t.Fatal(err)
	}
	bus.Freeze()
	if err := bus.Open(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bus.Close(context.Background()) })

	n := &recordingNotify{}
	p := topics.NewCorePublisher(func() events.Scope { return bus.Scope(topics.Module) },
		func() notify.Publisher { return n }, nil)
	p.BookImported(context.Background(), topics.BookImportedV1{BookID: "b1", Source: "import", FilePath: "/lib/a.m4b"})

	select {
	case got := <-heard:
		if got.BookID != "b1" || got.FilePath != "/lib/a.m4b" {
			t.Errorf("subscriber heard %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the bus subscriber never heard books.book.imported.v1")
	}
	if len(n.got) != 1 {
		t.Fatalf("notify got %d notifications, want 1", len(n.got))
	}
	got := n.got[0]
	if got.Topic != topics.BookImportedName || got.Title != "Book imported" {
		t.Errorf("notification topic %q title %q", got.Topic, got.Title)
	}
	if got.Entity == nil || got.Entity.Module != "books" || got.Entity.Kind != "books" || got.Entity.ID != "b1" {
		t.Errorf("entity = %+v, want books/books/b1", got.Entity)
	}
	want := map[string]string{"book_id": "b1", "source": "import", "file_path": "/lib/a.m4b"}
	if len(got.Fields) != len(want) {
		t.Errorf("fields = %v, want %v", got.Fields, want)
	}
	for k, v := range want {
		if got.Fields[k] != v {
			t.Errorf("field %s = %q, want %q", k, got.Fields[k], v)
		}
	}
}

// TestFields_TypedValues: numbers and bools are their JSON text, omitted fields
// are absent, and a string stays unquoted.
func TestFields_TypedValues(t *testing.T) {
	f, err := topics.Fields(topics.DedupMergedV1{EntityAID: "a", EntityBID: "b", EntityType: "book", CandidateID: 42})
	if err != nil {
		t.Fatal(err)
	}
	if f["candidate_id"] != "42" || f["entity_a_id"] != "a" {
		t.Errorf("fields = %v", f)
	}
	if _, ok := f["already_merged"]; ok {
		t.Errorf("already_merged is sent when false: %v", f)
	}
	f, _ = topics.Fields(topics.BookDeletedV1{BookID: "x", SoftDelete: true})
	if f["soft_delete"] != "true" || f["block_hash"] != "false" {
		t.Errorf("fields = %v", f)
	}
}

// TestCorePublisher_NoHandles: with no handles, and with a notify refusal, a
// publish neither panics nor blocks (fire-and-forget, as HEAD's bus was).
func TestCorePublisher_NoHandles(t *testing.T) {
	topics.NewCorePublisher(nil, nil, nil).BookDeleted(context.Background(), topics.BookDeletedV1{BookID: "x"})
	var nilPub *topics.CorePublisher
	nilPub.BookDeleted(context.Background(), topics.BookDeletedV1{BookID: "x"})
	refusing := &recordingNotify{err: notify.ErrUndeclaredTopic}
	topics.NewCorePublisher(func() events.Scope { return events.Scope{} },
		func() notify.Publisher { return refusing }, nil).
		BookQuarantined(context.Background(), topics.BookQuarantinedV1{BookID: "q"})
	if len(refusing.got) != 1 {
		t.Errorf("notify got %d, want 1", len(refusing.got))
	}
}
