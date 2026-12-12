// file: internal/books/topics/publisher.go
// guid: 260b4fce-5943-41cb-bf43-45c3e00c779a

package topics

import "context"

// Publisher is books' seam for announcing its notifiable events (F7-09). Every
// site that announces a book event calls it with the topic's typed payload, and
// no publish site names the plugin bus's types.
//
// It has a method for each of the seven topics that have an emitter today (R10).
// The other five (tags.written, dedup.detected, cover.changed,
// read_status.changed, scan.completed) are declared in Specs but have no
// publisher: adding an emitter for one is new behaviour, a follow-up of its own.
//
// Until the F7-09 flip the implementation is HEAD's plugin event bus
// (*plugin.EventBus), which rebuilds the exact plugin.Event each site sent
// before, so the dedup subscriber and the webhook plugin see no change. At the
// flip books swaps it for one that publishes the payload on Deps.Events (for the
// in-process subscribers) and through Deps.Notify.Publish (for the webhook
// rules), and internal/plugin has no importer left to keep it.
//
// A publish is fire-and-forget, as it is at HEAD: the methods return nothing,
// and an implementation logs its own failures. An implementation must be safe
// for concurrent use.
type Publisher interface {
	// BookImported announces books.book.imported.v1.
	BookImported(ctx context.Context, p BookImportedV1)
	// BookDeleted announces books.book.deleted.v1.
	BookDeleted(ctx context.Context, p BookDeletedV1)
	// MetadataAppliedEvent announces books.metadata.applied.v1.
	MetadataAppliedEvent(ctx context.Context, p MetadataAppliedV1)
	// FileOrganized announces books.file.organized.v1.
	FileOrganized(ctx context.Context, p FileOrganizedV1)
	// DedupMerged announces books.dedup.merged.v1.
	DedupMerged(ctx context.Context, p DedupMergedV1)
	// BookQuarantined announces books.book.quarantined.v1.
	BookQuarantined(ctx context.Context, p BookQuarantinedV1)
	// BookUnquarantined announces books.book.unquarantined.v1.
	BookUnquarantined(ctx context.Context, p BookUnquarantinedV1)
}
