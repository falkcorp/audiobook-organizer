// file: internal/plugin/books_publisher_test.go
// guid: 456ece07-40da-4d0f-99a7-7f5efe5044d2

package plugin

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
)

// TestBooksPublisher_HEADShapes pins that every topics.Publisher method puts on
// the bus the exact Event its publish site sent before the seam: the type, the
// book ID and every Data key and value (including keys sent empty and keys sent
// only sometimes). The want maps are the literals the sites held at HEAD.
func TestBooksPublisher_HEADShapes(t *testing.T) {
	cases := []struct {
		name    string
		publish func(ctx context.Context, p topics.Publisher)
		typ     EventType
		bookID  string
		data    map[string]any
	}{
		{
			name: "book imported, filesystem handler",
			publish: func(ctx context.Context, p topics.Publisher) {
				p.BookImported(ctx, topics.BookImportedV1{BookID: "b1", Source: "import", FilePath: "/l/a.m4b"})
			},
			typ: EventBookImported, bookID: "b1",
			data: map[string]any{"file_path": "/l/a.m4b", "source": "import"},
		},
		{
			name: "book imported, import folder",
			publish: func(ctx context.Context, p topics.Publisher) {
				p.BookImported(ctx, topics.BookImportedV1{BookID: "b1", Source: "import-folder", FilePath: "/l/dir"})
			},
			typ: EventBookImported, bookID: "b1",
			data: map[string]any{"file_path": "/l/dir", "source": "import-folder"},
		},
		{
			name: "book imported, itunes",
			publish: func(ctx context.Context, p topics.Publisher) {
				p.BookImported(ctx, topics.BookImportedV1{BookID: "b2", Source: "itunes"})
			},
			typ: EventBookImported, bookID: "b2",
			data: map[string]any{"source": "itunes"},
		},
		{
			name: "book deleted",
			publish: func(ctx context.Context, p topics.Publisher) {
				p.BookDeleted(ctx, topics.BookDeletedV1{BookID: "b3", SoftDelete: true})
			},
			typ: EventBookDeleted, bookID: "b3",
			data: map[string]any{"soft_delete": true, "block_hash": false},
		},
		{
			name: "metadata applied, empty message still sent",
			publish: func(ctx context.Context, p topics.Publisher) {
				p.MetadataAppliedEvent(ctx, topics.MetadataAppliedV1{BookID: "b4", Source: "audible"})
			},
			typ: EventMetadataApplied, bookID: "b4",
			data: map[string]any{"source": "audible", "message": ""},
		},
		{
			name: "file organized in place, empty operation id still sent",
			publish: func(ctx context.Context, p topics.Publisher) {
				p.FileOrganized(ctx, topics.FileOrganizedV1{BookID: "b5", OldPath: "/o", NewPath: "/n"})
			},
			typ: EventFileOrganized, bookID: "b5",
			data: map[string]any{"old_path": "/o", "new_path": "/n", "operation_id": ""},
		},
		{
			name: "file organized as a copy",
			publish: func(ctx context.Context, p topics.Publisher) {
				p.FileOrganized(ctx, topics.FileOrganizedV1{BookID: "b6", OldPath: "/o", NewPath: "/n", OperationID: "op", OriginalBookID: "b5"})
			},
			typ: EventFileOrganized, bookID: "b6",
			data: map[string]any{"old_path": "/o", "new_path": "/n", "operation_id": "op", "original_book_id": "b5"},
		},
		{
			name: "dedup merged",
			publish: func(ctx context.Context, p topics.Publisher) {
				p.DedupMerged(ctx, topics.DedupMergedV1{EntityAID: "a", EntityBID: "b", EntityType: "book", CandidateID: 42})
			},
			typ: EventDedupMerged, bookID: "a",
			data: map[string]any{"entity_b_id": "b", "entity_type": "book", "candidate_id": int64(42)},
		},
		{
			name: "dedup merged, already merged",
			publish: func(ctx context.Context, p topics.Publisher) {
				p.DedupMerged(ctx, topics.DedupMergedV1{EntityAID: "a", EntityBID: "b", EntityType: "book", CandidateID: 42, AlreadyMerged: true})
			},
			typ: EventDedupMerged, bookID: "a",
			data: map[string]any{"entity_b_id": "b", "entity_type": "book", "candidate_id": int64(42), "already_merged": true},
		},
		{
			name: "book quarantined",
			publish: func(ctx context.Context, p topics.Publisher) {
				p.BookQuarantined(ctx, topics.BookQuarantinedV1{
					BookID: "b7", Title: "T", Author: "A", FilePath: "/q", OriginalPath: "/o",
					Reason: "r", QuarantinedAt: "2026-12-12T00:00:00Z",
				})
			},
			typ: EventBookQuarantined, bookID: "b7",
			data: map[string]any{
				"title": "T", "author": "A", "file_path": "/q", "original_path": "/o",
				"reason": "r", "quarantined_at": "2026-12-12T00:00:00Z",
			},
		},
		{
			name: "book unquarantined",
			publish: func(ctx context.Context, p topics.Publisher) {
				p.BookUnquarantined(ctx, topics.BookUnquarantinedV1{BookID: "b8", FilePath: "/o", QuarantinePath: "/q"})
			},
			typ: EventBookUnquarantined, bookID: "b8",
			data: map[string]any{"file_path": "/o", "quarantine_path": "/q"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bus := NewEventBus()
			got := make(chan Event, 1)
			bus.Subscribe(tc.typ, func(_ context.Context, ev Event) error {
				got <- ev
				return nil
			})
			before := time.Now()
			tc.publish(context.Background(), bus)
			select {
			case ev := <-got:
				require.Equal(t, tc.typ, ev.Type)
				require.Equal(t, tc.bookID, ev.BookID)
				require.Equal(t, tc.data, ev.Data)
				require.Empty(t, ev.UserID)
				require.False(t, ev.Timestamp.Before(before), "timestamp is the publish time")
			case <-time.After(2 * time.Second):
				t.Fatal("no event published")
			}
		})
	}
}

// TestBooksPublisher_NilBus pins that a nil *EventBus publishes nothing and does
// not panic, as Server.publishEvent did without a bus.
func TestBooksPublisher_NilBus(t *testing.T) {
	var bus *EventBus
	var p topics.Publisher = bus
	ctx := context.Background()
	require.NotPanics(t, func() {
		p.BookImported(ctx, topics.BookImportedV1{BookID: "b"})
		p.BookDeleted(ctx, topics.BookDeletedV1{BookID: "b"})
		p.MetadataAppliedEvent(ctx, topics.MetadataAppliedV1{BookID: "b"})
		p.FileOrganized(ctx, topics.FileOrganizedV1{BookID: "b"})
		p.DedupMerged(ctx, topics.DedupMergedV1{EntityAID: "b"})
		p.BookQuarantined(ctx, topics.BookQuarantinedV1{BookID: "b"})
		p.BookUnquarantined(ctx, topics.BookUnquarantinedV1{BookID: "b"})
	})
}
