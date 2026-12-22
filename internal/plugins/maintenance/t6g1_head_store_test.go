// file: internal/plugins/maintenance/t6g1_head_store_test.go
// guid: d83c6adb-0df9-4261-bb3d-b053dd5d43c5

package maintenance

import (
	"github.com/falkcorp/audiobook-organizer/internal/authorevidence"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// t6g1HeadStore is HEAD's store: the plugin's OpsStore plus the reads that
// are a helper over it rather than a method of it.
type t6g1HeadStore struct{ OpsStore }

// wrappedStore is the store the server built, for storeTypeName.
func (s t6g1HeadStore) wrappedStore() any { return s.OpsStore }

// GetAuthorEvidence is authorevidence.Read over the plugin's store.
func (s t6g1HeadStore) GetAuthorEvidence(book *database.Book) (authorevidence.Evidence, error) {
	return authorevidence.Read(s.OpsStore, book)
}

// AuthorRefCounts is the unfiltered per-author reference count, through the
// decorator chain.
func (s t6g1HeadStore) AuthorRefCounts() (map[int]int, error) {
	return database.AuthorRefCounts(s.OpsStore)
}

// AuthorFileRefCounts is the unfiltered per-author file count over every book
// that references the author by any route, in any state.
func (s t6g1HeadStore) AuthorFileRefCounts() (map[int]int, error) {
	return database.AuthorFileRefCounts(s.OpsStore)
}

// AuthorRefBucketCounts is the per-author reference count split into live,
// trashed and dangling references.
func (s t6g1HeadStore) AuthorRefBucketCounts() (map[int]database.AuthorRefBuckets, error) {
	return database.AuthorRefBucketCounts(s.OpsStore)
}

// CanMergeDelete is whether the plugin's store merge-deletes authors.
func (s t6g1HeadStore) CanMergeDelete() bool {
	_, ok := database.AsCapability[database.AuthorMergeDeleter](s.OpsStore)
	return ok
}

// CanModifyBookCredits is whether the plugin's store commits a book's credits and
// row together.
func (s t6g1HeadStore) CanModifyBookCredits() bool {
	_, ok := database.AsCapability[database.BookCreditsModifier](s.OpsStore)
	return ok
}

// VerifyAuthorUnlinked is the shared pre-delete link check.
func (s t6g1HeadStore) VerifyAuthorUnlinked(authorID int) error {
	return database.VerifyAuthorUnlinked(s.OpsStore, authorID)
}
