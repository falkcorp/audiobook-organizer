// file: internal/server/handlers/audiobooks/interfaces.go
// version: 1.19.2
// guid: 110386de-3e07-4ef3-b0e0-2e717a249e91
// last-edited: 2026-12-12

// Narrow dependency interfaces for the audiobooks-domain HTTP handlers (the
// main library list / CRUD domain: list, count, facets, soft-delete /
// restore / purge, cover art, get, segments, book files, track-info extract,
// relocate, segment tags, metadata history, field states, undo,
// external IDs, user tags, batch update / operations, changelog, changes).
//
// Each interface lists only what the handlers actually call so package
// audiobookshandler stays decoupled from the concrete store / service
// implementations and never imports package server (which would create an
// import cycle).
//
// The package is named audiobookshandler (not "audiobooks") to avoid clashing
// with the existing internal/audiobooks package, which is imported here as
// audiobookspkg for its shared ListFilters / FieldFilter / IsPerUserField /
// AudiobookDetail types.
//
// Helpers that the handlers share with files that STAY in package server
// (library_list_warmer.go, server_maintenance_deps.go, server_lifecycle.go)
// are NOT abstracted here — they are relocated to
// internal/server/audiobooks_helpers.go (package server) and the controller
// injects thin func closures that wrap them. See handler.go's injected func
// fields (buildListResponse, isProtectedPath, enrichBook, getFieldStates,
// getExternalIDStore; events is books' publisher seam).

package audiobookshandler

import (
	"context"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	audiobookspkg "github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/batch"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// AudiobookBookStore reads and updates the book row.
type AudiobookBookStore interface {
	GetBookByID(id string) (*database.Book, error)
	UpdateBook(id string, book *database.Book) (*database.Book, error)
	// ModifyBook is the column-scoped read-modify-write the reconcile and
	// relocate handlers use for the book row (database.BookMutator.ModifyBook).
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	// MarkNeedsRescan flags the book for a full re-read by the next scan.
	//
	// This is the ONLY per-book forced rescan that is precise. The alternative --
	// triggering library.scan with folder_path + force_update -- nils the scan
	// cache for everything in scope, and folders are not uniformly small: measured
	// 2026-08-24, /mnt/bigdata/books/newbooks/audiobooks holds 1,458 files
	// directly, so "rescan this one book" would re-read all 1,458.
	//
	// It is precise because the scan already honours the flag end-to-end:
	// GetDirtyBookFolders adds the parent directory of the book's recorded path
	// and of each of its book_file rows to the scan list, but only when it is under an enabled import path, the library root or
	// the iTunes media root (scanner dirtyFolderScope; ForceRescanAudiobook
	// refuses a book outside them rather than flag it for nothing), and
	// classifySkipFile returns false for a book with NeedsRescan set while still
	// skipping every unchanged sibling in that directory. Cost is one directory
	// walk plus one book.
	MarkNeedsRescan(bookID string) error
}

// AudiobookFileStore covers the book's files.
type AudiobookFileStore interface {
	GetBookFiles(bookID string) ([]database.BookFile, error)
	GetBookFileByID(bookID, fileID string) (*database.BookFile, error)
	UpdateBookFile(id string, file *database.BookFile) error
	UpsertBookFile(file *database.BookFile) error
	PatchBookFileFields(bookID, fileID string, patch database.BookFileFieldPatch) (before, after *database.BookFile, err error)
}

// AudiobookHistoryStore covers change history.
type AudiobookHistoryStore interface {
	RecordMetadataChange(record *database.MetadataChangeRecord) error
	GetBookChangeHistory(bookID string, limit int) ([]database.MetadataChangeRecord, error)
	GetMetadataChangeHistory(bookID, field string, limit int) ([]database.MetadataChangeRecord, error)
	GetBookChanges(bookID string) ([]*database.OperationChange, error)
}

// AudiobookTagStore reads detailed tags.
type AudiobookTagStore interface {
	GetBookTagsDetailed(bookID string) ([]database.BookTag, error)
}

// AudiobookFacetStore reads library-wide facets.
type AudiobookFacetStore interface {
	GetDistinctGenres() ([]string, error)
	GetDistinctLanguages() ([]string, error)
}

// AudiobookCreditStore reads authors and narrators.
type AudiobookCreditStore interface {
	GetAuthorByID(id int) (*database.Author, error)
	GetNarratorByID(id int) (*database.Narrator, error)
	GetBookAuthors(bookID string) ([]database.BookAuthor, error)
	GetBookNarrators(bookID string) ([]database.BookNarrator, error)
}

// AudiobookSyncStore records write-out timestamps.
type AudiobookSyncStore interface {
	SetLastWrittenAt(bookID string, t time.Time) error
}

// AudiobooksStore is the narrow database.Store subset the audiobooks handlers
// require for direct store access (i.e. the calls the handlers made through
// s.Ops() that are part of the stable database.Store contract). The concrete
// database.Store implementations satisfy it. Resolved lazily through a provider
// closure (getStore) so a router-integration test that swaps server.store
// post-wire is still observed (mirrors the dedup / duplicates / system handler
// getStore seam).
//
// NOTE: the handlers ALSO probe the live store for optional/decorator-only
// methods via inline type assertions (ListBooksWithFileErrors,
// GetAllBookIDsForQuickQuery, GetBookFilesForIDsCore, Unwrap, InvalidateLibraryStats).
// Those are intentionally NOT listed here — they resolve against the dynamic
// type of the value the provider returns (s.Ops(), the concrete store), so
// they keep working as long as getStore returns the un-stripped store.
//
// Split into the 8 interfaces above on 2026-08-18. This name is retained as
// their composition so the method set is byte-identical and no consumer moves; the
// type checker proves it.
type AudiobooksStore interface {
	AudiobookBookStore
	AudiobookFileStore
	AudiobookHistoryStore
	AudiobookTagStore
	AudiobookFacetStore
	AudiobookCreditStore
	AudiobookSyncStore
}

// AudiobookReader AudiobookReader is the plain read side: fetch one book, its tag comparison view, and the library count.
type AudiobookReader interface {
	GetAudiobook(ctx context.Context, id string) (*database.Book, error)
	GetAudiobookTags(ctx context.Context, id, compareID, snapshotTS string) (map[string]any, error)
	CountAudiobooks(ctx context.Context) (int, error)
}

// AudiobookTrashService AudiobookTrashService is the soft-delete lifecycle: list and count what is in the trash, flag the books holding listening state, restore one, delete one, discard one's progress and purge it, and purge.
type AudiobookTrashService interface {
	GetSoftDeletedBooks(ctx context.Context, limit, offset int, olderThanDays *int) ([]database.Book, error)
	// CountSoftDeletedBooks is the exact trash size. It replaced a
	// fetch-10,000-and-len() whose count saturated and whose error was
	// swallowed into total:0 — callers must surface the error, never zero it.
	CountSoftDeletedBooks(ctx context.Context, olderThanDays *int) (int, error)
	// LastPurgeBreakdown is the purgeable-versus-blocked split of the most
	// recent purge pass or preview (nil before one has run since the server
	// started). The trash listing shows it; it is never recomputed per request.
	LastPurgeBreakdown() *audiobookspkg.PurgeBreakdown
	RestoreAudiobook(ctx context.Context, id string) (*database.Book, error)
	DeleteAudiobook(ctx context.Context, id string, opts *audiobookspkg.DeleteAudiobookOptions) (map[string]any, error)
	// TrashProgress flags the trashed books a user still has listening
	// state on (the state the nightly purge keeps them for).
	TrashProgress(ctx context.Context, bookIDs []string) (map[string]audiobookspkg.TrashProgressInfo, error)
	// DiscardProgressAndPurge clears every user's listening state on one
	// trashed book and purges it. It refuses a book not in the trash.
	DiscardProgressAndPurge(ctx context.Context, id, actor string) (*audiobookspkg.DiscardProgressResult, error)
}

// AudiobookPurgeFileService AudiobookPurgeFileService is the journal of file removals an earlier purge pass decided on and did not finish: how many are waiting, and the owner's choice to forget the ones that can never finish.
type AudiobookPurgeFileService interface {
	// PendingFileRemovals counts the files an earlier purge pass decided to
	// remove and did not finish (its journal of pending removals), apart from
	// the ones waiting for a folder that is missing or empty. It is read live,
	// not measured by a pass: the trash listing shows it so the owner can
	// finish them even when the trash itself is empty.
	PendingFileRemovals() (audiobookspkg.PendingFileCounts, error)
	// ForgetWaitingFileRecords is the owner's explicit choice to delete the
	// journal records that wait for a folder that is missing or empty. It
	// deletes records only, never a file or a book, and refuses without an
	// activity log to record it in.
	// WaitingFileRecordPaths lists those files (at most the number one forget
	// may take, with the true total) so the owner sees which they are before
	// forgetting; ForgetWaitingFileRecords then takes only the paths it was sent.
	WaitingFileRecordPaths() (audiobookspkg.WaitingFilePaths, error)
	ForgetWaitingFileRecords(ctx context.Context, actor string, shown []string) (*audiobookspkg.ForgetWaitingResult, error)
}

// AudiobookUserTagService AudiobookUserTagService is the user-tag surface: enumerate, read per book, and batch add/remove.
type AudiobookUserTagService interface {
	ListAllUserTags() ([]database.TagWithCount, error)
	GetBookUserTags(bookID string) ([]string, error)
	BatchUpdateUserTags(bookIDs, addTags, removeTags []string) (int, error)
	// ScopedTagFacets counts tags over every book a list request matches
	// (GET /audiobooks/facets?scoped=1 — the Library Browse-by-Tag chips).
	ScopedTagFacets(ctx context.Context, search string, authorID, seriesID *int, f audiobookspkg.ListFilters) (audiobookspkg.ScopedTagFacets, error)
}

// AudiobookViewDecorator AudiobookViewDecorator turns raw book rows into the detail shape the list endpoints return, and drops the caches that shape is built from.
type AudiobookViewDecorator interface {
	EnrichAudiobooksWithNames(books []database.Book) []audiobookspkg.AudiobookDetail
	InvalidateListCache()
}

// AudiobookService is the narrow *audiobookspkg.AudiobookService subset the
// moved handlers use. The four list-pipeline-only methods (GetAudiobooks,
// FetchBookFilesForBooks, EnrichAudiobooksWithNamesAndFiles,
// CountAudiobooksFiltered) are NOT here: they are only called by
// buildAudiobookListResponse, which stays in package server (the relocated
// audiobooks_helpers.go calls the concrete service) and is reached from the
// listAudiobooks handler via the injected buildListResponse closure.
//
// Split into the 4 interfaces above on 2026-08-18. This name is retained as
// their composition so the method set is byte-identical and no consumer moves; the
// type checker proves it.
type AudiobookService interface {
	AudiobookReader
	AudiobookTrashService
	AudiobookPurgeFileService
	AudiobookUserTagService
	AudiobookViewDecorator
}

// AudiobookUpdater is the narrow *audiobookspkg.AudiobookUpdateService subset
// used by updateAudiobook. UpdateAudiobookWithWarnings performs the
// full-column replacement and returns the updated book, plus the warnings of
// an edit that committed only in part (its field locks, change history or
// author credits were not saved), which the handler returns to the client.
type AudiobookUpdater interface {
	UpdateAudiobookWithWarnings(ctx context.Context, id string, payload map[string]any) (*database.Book, []string, error)
}

// MetadataStateService is the narrow *metafetch.MetadataStateService subset used
// by undoMetadataChange / undoLastApply. LoadMetadataState is NOT here — it
// returns an unexported map type, so getAudiobookFieldStates reaches it through
// the injected getFieldStates closure instead.
type MetadataStateService interface {
	SetOverride(bookID, field string, value any, locked bool) error
	ClearOverride(bookID, field string) error
}

// MetadataFetchService is the narrow *metafetch.Service subset used by
// undoMetadataChange / undoLastApply. It has no cache-invalidation method: the
// undos write through ModifyBook, and the store marks a book's cached
// candidates Stale in that write when the title or author changes
// (database candidateSearchIdentityChanged).
type MetadataFetchService interface {
	// UndoLastApply reverts the book's most recent metadata apply, field by
	// field, with a compare-and-set on the value the apply wrote.
	UndoLastApply(bookID string) (*metafetch.UndoApplyResult, error)
	// UndoFieldChange undoes the newest recorded change to one field of the
	// book row (compare-and-set; ErrFieldChangedSince when edited since).
	UndoFieldChange(bookID, field string) (*metafetch.UndoApplyResult, error)
}

// BatchService is the narrow *batch.BatchService subset used by
// batchUpdateAudiobooks / batchOperations.
type BatchService interface {
	UpdateAudiobooks(req *batch.BatchUpdateRequest) *batch.BatchResponse
	ExecuteOperations(req *batch.BatchOperationsRequest) *batch.BatchResponse
}

// ChangelogService is the narrow *activity.ChangelogService subset used by
// getBookChangelog. mayRead filters the book's change-journal rows before the
// entries are capped (see activity.ChangelogService.GetBookChangelog).
type ChangelogService interface {
	GetBookChangelog(bookID string, mayRead func(*database.OperationChange) bool) ([]activity.ChangeLogEntry, error)
}

// ExternalIDStore is the narrow external-ID lookup used by getAudiobookExternalIDs.
// The server-side asExternalIDStore(s.Ops()) adapter produces a value that
// satisfies this (it returns nil when the store doesn't implement external IDs).
// Reached through the injected getExternalIDStore closure so this package does
// not depend on the server-package adapter.
type ExternalIDStore interface {
	GetExternalIDsForBook(bookID string) ([]database.ExternalIDMapping, error)
}
