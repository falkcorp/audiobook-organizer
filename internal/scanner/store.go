// file: internal/scanner/store.go
// guid: 0a5f8c34-9b26-4e71-83d0-6f2a41e75b98

package scanner

import (
	"context"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/foldernames"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
)

// The store surface this package needs, measured with an empty-interface
// compiler probe under -gcflags=-e: 22 direct calls plus two forwarding
// constraints, exhaustive. It was database.Store -- 398 methods -- until
// 2026-08-19, and could not be narrowed sooner: merge.FollowBookIDChange took
// the union until #2581 and its interface was unexported until #2587.
// Since measured, 2026-10-06 added DeleteRaw and the scan history pair
// (scanHistoryStore) for the scan identity hold; re-measure before trusting
// the count above.
//
// Grouped so no group exceeds interfacebloat's limit of 8, and so the hash
// lookups -- the reason a scan is fast -- read as one thing.

// scanHashLookup is the dedup fast path: six different hashes, each answering
// "have I already seen this file/book?" before any expensive work happens.
type scanHashLookup interface {
	GetBookByFileHash(hash string) (*database.Book, error)
	GetBookByOriginalHash(hash string) (*database.Book, error)
	GetBookByOrganizedHash(hash string) (*database.Book, error)
	GetBookBySegmentFileHash(hash string) (*database.Book, error)
	GetBooksByMetadataSourceHash(hash string) ([]database.Book, error)
	IsHashBlocked(hash string) (bool, error)
	// BookFilesWithHash answers every book_file row, live and retired, whose
	// FileHash or OriginalFileHash is hash. Named here (not reached through
	// database.AsCapability alone) so a test decorator that embeds
	// scannerStore forwards it like the other lookups; the retired-content
	// check (retiredHolderOfHash) must never see it missing.
	BookFilesWithHash(hash string) ([]database.BookFile, error)
}

type scanBookLookup interface {
	GetBookByID(id string) (*database.Book, error)
	GetBookByFilePath(path string) (*database.Book, error)
	GetBooksByTitleInDir(normalizedTitle, dirPath string) ([]database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	// GetBookFileByPath finds the stored row a scanned file's upsert will
	// merge with, so a changed content hash can be probed before the merge
	// decides whether the audio-derived data still belongs to the file.
	GetBookFileByPath(filePath string) (*database.BookFile, error)
	// BookFilesAtPath is the complete multi-row path lookup the ownership
	// check (checkFileOwnership) prefers over GetBookFileByPath's single-row
	// index; see database.BookFileRowsAtPath.
	BookFilesAtPath(path string) ([]database.BookFile, error)
	// Added 2026-08-24 for the queued library.ai-parse operation: a batch that
	// runs after auto-organize must follow the version group to the primary
	// rather than writing to the row organize demoted. See
	// saveAIFieldsToPrimary.
	GetBooksByVersionGroup(groupID string) ([]database.Book, error)
	// The chapter table: a hash-duplicate version link hands the group's
	// primary on through versionprimary.EnsureSinglePrimary, whose ranking
	// reads it (handOffLinkedGroup).
	database.ChapterReader
}

type scanBookWriter interface {
	CreateBook(book *database.Book) (*database.Book, error)
	UpdateBook(id string, book *database.Book) (*database.Book, error)
	// ModifyBook is the lost-update-safe write for a site that read the row
	// earlier (the organizer-ID relink, the queued AI parse).
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	// ModifyBookFile moves a row along with its book (moveRowsWithRelink).
	ModifyBookFile(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error)
	// BatchUpsertScannedBookFiles, not BatchUpsertBookFiles: the scanner stats
	// every file it writes, so it is the one caller allowed to clear Missing.
	BatchUpsertScannedBookFiles(rows []database.ScannedBookFile) error
	// MoveBookFilesToBookBulk hands rows of deleted books to the book a scan
	// gives their files to (takeOrphanRows).
	MoveBookFilesToBookBulk(moves []database.BookFileMove, targetBookID string) error
}

type scanEntityStore interface {
	GetAuthorByName(name string) (*database.Author, error)
	GetAuthorByID(id int) (*database.Author, error)
	CreateAuthor(name string) (*database.Author, error)
	// ModifyBookAuthors records a multi-author credit's co-authors
	// (creditScannedAuthors), add-only under the junction lock.
	ModifyBookAuthors(bookID string, fn func([]database.BookAuthor) ([]database.BookAuthor, error)) ([]database.BookAuthor, error)
	GetSeriesByName(name string, authorID *int) (*database.Series, error)
	CreateSeries(name string, authorID *int) (*database.Series, error)
	// foldernames.Store feeds the folder parse's evidence
	// (FolderNameEvidence): the author and series lists, a series' books
	// (to tell a real series from author junk) and the authority lists.
	foldernames.Store
	scanWorksStore
}

// scanWorksStore is the works surface: the per-book association lookups, and
// the works lookup cache's load (see scanner.go worksLookupCache).
type scanWorksStore interface {
	GetAllWorks() ([]database.Work, error)
	// ForEachWork is the cancelable works load the works lookup cache uses.
	ForEachWork(ctx context.Context, visit func(database.Work) error) error
	// WorksGeneration lets the works lookup cache survive a scan restart: a
	// cache whose generation still matches the store's is reused, not reloaded.
	WorksGeneration() uint64
	CreateWork(work *database.Work) (*database.Work, error)
}

// scanProgressStore is the per-path bookkeeping that lets a rescan skip files
// and back off on ones that keep failing.
type scanProgressStore interface {
	UpdateScanCache(bookID string, mtime int64, size int64) error
	// MarkNeedsRescan re-arms the per-book rescan flag that UpdateScanCache
	// clears. writeBackScanCache needs it to stop the rescan-age gate deferring
	// a file that is still being written.
	MarkNeedsRescan(bookID string) error
	IncrScanFailCount(pathHash string) (int, error)
	ResetScanFailCount(pathHash string) error
	scanRawStore
	// The scan's own history rows (scanHistoryStore): embedded here, not in
	// scannerStore, to keep both under interfacebloat's limit.
	scanHistoryStore
}

// scanRawStore is the raw key-value rows the scanner keeps its own markers in.
type scanRawStore interface {
	// GetRaw/SetRaw hold the batch AI parse's per-file give-up markers
	// (ai_parse_giveup.go) -- the same kind of per-path "stop retrying a file
	// that keeps failing" bookkeeping as scanProgressStore's fail count. Raw KV
	// rather than a Book column: the marker is keyed by PATH so a rename makes
	// the file eligible again with no reset step, and it needs no schema
	// change. Both are on database.Store (RawKVStore), so a Store-embedding
	// decorator satisfies this without a type assertion.
	GetRaw(key string) ([]byte, error)
	SetRaw(key string, value []byte) error
	// DeleteRaw clears a book's scan identity proposal once the file agrees
	// with the row again (scan_identity_hold.go).
	DeleteRaw(key string) error
	// ScanPrefixPage and DeleteRawBatch read and clear the books owed an AI
	// parse (ai_parse_owed.go).
	ScanPrefixPage(prefix, after string, limit int) (pairs []database.KVPair, next string, err error)
	DeleteRawBatch(keys []string) error
}

// scanHistoryStore records the scanner's own book writes in the metadata
// change history (recordScanHistory): the history write, plus the series
// lookup that renders a series id as its name (the author lookup is on
// scanEntityStore). Together with GetAuthorByID it is
// database.BookEditHistoryStore.
type scanHistoryStore interface {
	RecordMetadataChange(record *database.MetadataChangeRecord) error
	GetSeriesByID(id int) (*database.Series, error)
}

// scannerStore is the whole surface the package globals carry.
type scannerStore interface {
	scanHashLookup
	scanBookLookup
	scanBookWriter
	scanEntityStore
	scanProgressStore
	// The lock guard's surface (field-state rows + the legacy blob), owned by
	// internal/books/store so the scanner and every metafetch apply path read
	// locks the same way.
	database.MetadataFieldStateReader

	// Forwarded, embedded by name so each re-narrows on its own.
	scanServiceStore
	merge.UserProgressMerger
}
