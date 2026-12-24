// file: internal/diagnostics/service.go
// guid: d1a9n0st-1cs0-s3rv-1c3z-1pexp0rt001

package diagnostics

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// ExportOpID is HEAD's id of the diagnostics export operation. The export is
// core.diagnostics.export (F8-04a) and nothing starts this operation any more,
// but v2 rows written before the tasks flip keep it, and their results name
// the archive's path on disk: opaccess withholds that path from a reader
// without settings.manage by comparing against this one constant.
const ExportOpID = "diagnostics.export"

// Service reads the library and the server's records for the diagnostics
// bundle's books sections (Sections) and for the AI analysis.
type Service struct {
	db         Store
	aiPipeline any // *ai.Pipeline or nil
}

// NewService creates a new diagnostics Service.
func NewService(db Store, aiPipeline any) *Service {
	return &Service{
		db:         db,
		aiPipeline: aiPipeline,
	}
}

// SlimBook is a reduced representation of a book for diagnostics export.
type SlimBook struct {
	ID                   string  `json:"id"`
	Title                string  `json:"title"`
	AuthorID             *int    `json:"author_id,omitempty"`
	Narrator             *string `json:"narrator,omitempty"`
	SeriesID             *int    `json:"series_id,omitempty"`
	Format               string  `json:"format,omitempty"`
	Duration             *int    `json:"duration,omitempty"`
	FilePath             string  `json:"file_path"`
	FileSize             *int64  `json:"file_size,omitempty"`
	VersionGroupID       *string `json:"version_group_id,omitempty"`
	IsPrimaryVersion     *bool   `json:"is_primary_version,omitempty"`
	WorkID               *string `json:"work_id,omitempty"`
	ITunesPersistentID   *string `json:"itunes_persistent_id,omitempty"`
	AudiobookReleaseYear *int    `json:"audiobook_release_year,omitempty"`
	Publisher            *string `json:"publisher,omitempty"`
	LibraryState         *string `json:"library_state,omitempty"`
	MarkedForDeletion    *bool   `json:"marked_for_deletion,omitempty"`
}

// ToSlimBook converts a database.BookCore to a SlimBook.
func ToSlimBook(b database.BookCore) SlimBook {
	return SlimBook{
		ID:                   b.ID,
		Title:                b.Title,
		AuthorID:             b.AuthorID,
		Narrator:             b.Narrator,
		SeriesID:             b.SeriesID,
		Format:               b.Format,
		Duration:             b.Duration,
		FilePath:             b.FilePath,
		FileSize:             b.FileSize,
		VersionGroupID:       b.VersionGroupID,
		IsPrimaryVersion:     b.IsPrimaryVersion,
		WorkID:               b.WorkID,
		ITunesPersistentID:   b.ITunesPersistentID,
		AudiobookReleaseYear: b.AudiobookReleaseYear,
		Publisher:            b.Publisher,
		LibraryState:         b.LibraryState,
		MarkedForDeletion:    b.MarkedForDeletion,
	}
}

// systemInfo is the structure written to system_info.json.
type systemInfo struct {
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	GoVersion   string `json:"go_version"`
	BookCount   int    `json:"book_count"`
	AuthorCount int    `json:"author_count"`
	SeriesCount int    `json:"series_count"`
	Category    string `json:"category"`
	Description string `json:"description"`
}

// authorWithCounts extends Author with book/file counts.
type authorWithCounts struct {
	database.Author
	BookCount int `json:"book_count"`
	FileCount int `json:"file_count"`
}

// seriesWithCounts extends Series with book/file counts.
type seriesWithCounts struct {
	database.Series
	BookCount int `json:"book_count"`
	FileCount int `json:"file_count"`
}

// versionGroup represents a group of books sharing a version group ID.
type versionGroup struct {
	GroupID string     `json:"group_id"`
	Books   []SlimBook `json:"books"`
}

// missingFieldEntry records a book with missing metadata fields.
type missingFieldEntry struct {
	BookID        string   `json:"book_id"`
	Title         string   `json:"title"`
	MissingFields []string `json:"missing_fields"`
}

// HiddenBooks is what a bundle leaves out of the library: the books, and how
// many of each author's and series' counted books they are.
type HiddenBooks struct {
	Has                func(bookID string) bool
	ByAuthor, BySeries map[int]int
}

func (h *HiddenBooks) has(bookID string) bool { return h != nil && h.Has(bookID) }

// rest is count without the hidden books of id in by (h.ByAuthor or
// h.BySeries), and whether anything the reader may see is left of it.
func rest(by map[int]int, id, count int) (int, bool) {
	less := by[id]
	return max(count-less, 0), less == 0 || count > less
}

// ExportOptions narrows what a bundle's books sections carry to what the person
// who asked for it may read. The bundle is built by a task after the request is
// gone, so the reader's permissions are resolved by the caller of Sections (the
// run's viewer) and handed in as these functions; the zero value keeps
// everything whole.
type ExportOptions struct {
	// Hidden is the books the reader may not see: the library, version and
	// missing-field files leave them out, and authors.json and series.json the
	// authors and series only they have. nil hides none.
	Hidden *HiddenBooks
	// Operation sees each operation row that would go into operations.json and
	// returns the row to write (its result and params may be blanked) and
	// whether to include it at all. nil keeps every row whole.
	Operation func(database.OperationV2Row) (database.OperationV2Row, bool)
	// Log sees each server log row that would go into logs.json, as Operation
	// does for operation rows. nil keeps every row whole.
	Log func(database.SystemActivityLog) (database.SystemActivityLog, bool)
	// CoreRuns lists the newest task runs that are core's under the tasks flip
	// (F5-18), which the v2 store never holds, already narrowed to what the
	// export's requester may read. Written beside the v2 rows, after Operation
	// judges those. nil: none. A failed listing is said in the bundle, not fatal.
	CoreRuns func() ([]database.OperationV2Row, error)
}

// CollectAllBooks paginates through GetAllBooksCore until no more results.
func (ds *Service) CollectAllBooks() ([]database.BookCore, error) {
	const pageSize = 10000
	var allBooks []database.BookCore
	offset := 0
	for {
		books, err := ds.db.GetAllBooksCore(pageSize, offset)
		if err != nil {
			return nil, err
		}
		if len(books) == 0 {
			break
		}
		allBooks = append(allBooks, books...)
		offset += pageSize
	}
	return allBooks, nil
}
