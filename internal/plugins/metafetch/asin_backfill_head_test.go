// file: internal/plugins/metafetch/asin_backfill_head_test.go
// version: 1.0.0
// guid: 537ced33-dc53-4a5e-a5b0-fcf232a89f67
// last-edited: 2026-12-07

package metafetch

import (
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

const (
	asinBackfillCheckpointInterval = 15 * time.Minute
)

// headASINBackfillWriter is HEAD's writes for the core: the store's ModifyBook,
// RecordMetadataChange and SetRaw (both key families).
type headASINBackfillWriter struct{ store asinBackfillStore }

func (h headASINBackfillWriter) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	return h.store.ModifyBook(id, fn)
}
func (h headASINBackfillWriter) RecordMetadataChange(record *database.MetadataChangeRecord) error {
	return h.store.RecordMetadataChange(record)
}
func (h headASINBackfillWriter) SetRawASINMiss(key string, value []byte) error {
	return h.store.SetRaw(key, value)
}
func (h headASINBackfillWriter) SetRawPCache(key string, value []byte) error {
	return h.store.SetRaw(key, value)
}
