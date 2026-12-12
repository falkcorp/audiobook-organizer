// file: internal/plugin/books_publisher.go
// guid: a058f4ff-fe51-4a82-b91f-8c21c76cfb00

package plugin

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
)

// *EventBus is books' topics.Publisher until the F7-09 flip: each method
// rebuilds the exact Event its publish site sent before the seam existed (type,
// book ID and Data keys), so the dedup subscriber and the webhook plugin see no
// change. At the flip books swaps in a publisher over Deps.Events and
// Deps.Notify, and this file goes with the rest of the package.
//
// The methods are nil-safe: a nil *EventBus publishes nothing, as
// Server.publishEvent did for a server without a bus.
var _ topics.Publisher = (*EventBus)(nil)

// publishBooks publishes ev unless b is nil.
func (b *EventBus) publishBooks(ctx context.Context, ev Event) {
	if b == nil {
		return
	}
	b.Publish(ctx, ev)
}

// BookImported publishes book.imported. file_path is sent when set: the
// filesystem and import-folder handlers send it, the iTunes import does not.
func (b *EventBus) BookImported(ctx context.Context, p topics.BookImportedV1) {
	data := map[string]any{"source": p.Source}
	if p.FilePath != "" {
		data["file_path"] = p.FilePath
	}
	b.publishBooks(ctx, NewEvent(EventBookImported, p.BookID, data))
}

// BookDeleted publishes book.deleted.
func (b *EventBus) BookDeleted(ctx context.Context, p topics.BookDeletedV1) {
	b.publishBooks(ctx, NewEvent(EventBookDeleted, p.BookID, map[string]any{
		"soft_delete": p.SoftDelete,
		"block_hash":  p.BlockHash,
	}))
}

// MetadataAppliedEvent publishes metadata.applied; message is always sent, empty or
// not, as the apply path sent it.
func (b *EventBus) MetadataAppliedEvent(ctx context.Context, p topics.MetadataAppliedV1) {
	b.publishBooks(ctx, NewEvent(EventMetadataApplied, p.BookID, map[string]any{
		"source":  p.Source,
		"message": p.Message,
	}))
}

// FileOrganized publishes file.organized. operation_id is always sent (the
// in-place path sent it even when empty); original_book_id only for the copy
// path, which is the one that sets it.
func (b *EventBus) FileOrganized(ctx context.Context, p topics.FileOrganizedV1) {
	data := map[string]any{
		"old_path":     p.OldPath,
		"new_path":     p.NewPath,
		"operation_id": p.OperationID,
	}
	if p.OriginalBookID != "" {
		data["original_book_id"] = p.OriginalBookID
	}
	b.publishBooks(ctx, NewEvent(EventFileOrganized, p.BookID, data))
}

// DedupMerged publishes dedup.merged keyed by EntityAID; already_merged is sent
// only when true, as the stale-candidate path sent it.
func (b *EventBus) DedupMerged(ctx context.Context, p topics.DedupMergedV1) {
	data := map[string]any{
		"entity_b_id":  p.EntityBID,
		"entity_type":  p.EntityType,
		"candidate_id": p.CandidateID,
	}
	if p.AlreadyMerged {
		data["already_merged"] = true
	}
	b.publishBooks(ctx, NewEvent(EventDedupMerged, p.EntityAID, data))
}

// BookQuarantined publishes book.quarantined.
func (b *EventBus) BookQuarantined(ctx context.Context, p topics.BookQuarantinedV1) {
	b.publishBooks(ctx, NewEvent(EventBookQuarantined, p.BookID, map[string]any{
		"title":          p.Title,
		"author":         p.Author,
		"file_path":      p.FilePath,
		"original_path":  p.OriginalPath,
		"reason":         p.Reason,
		"quarantined_at": p.QuarantinedAt,
	}))
}

// BookUnquarantined publishes book.unquarantined.
func (b *EventBus) BookUnquarantined(ctx context.Context, p topics.BookUnquarantinedV1) {
	b.publishBooks(ctx, NewEvent(EventBookUnquarantined, p.BookID, map[string]any{
		"file_path":       p.FilePath,
		"quarantine_path": p.QuarantinePath,
	}))
}
