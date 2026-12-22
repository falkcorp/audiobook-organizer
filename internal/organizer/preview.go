// file: internal/organizer/preview.go
// guid: f1a2b3c4-d5e6-7890-abcd-ef1234567890

package organizer

import (
	"fmt"
	"os"
	"path/filepath"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// PreviewStep describes a single step in the organize preview.
type PreviewStep struct {
	Action      string         `json:"action"`
	Description string         `json:"description"`
	From        string         `json:"from,omitempty"`
	To          string         `json:"to,omitempty"`
	Files       []string       `json:"files,omitempty"`
	Tags        map[string]any `json:"tags,omitempty"`
	CoverURL    string         `json:"cover_url,omitempty"`
	Warning     string         `json:"warning,omitempty"`
}

// PreviewResponse is the full response for a preview-organize request.
type PreviewResponse struct {
	Steps         []PreviewStep `json:"steps"`
	NeedsCopy     bool          `json:"needs_copy"`
	NeedsRename   bool          `json:"needs_rename"`
	CurrentPath   string        `json:"current_path"`
	TargetPath    string        `json:"target_path"`
	IsProtected   bool          `json:"is_protected"`
	HasBookFiles  bool          `json:"has_book_files"`
	BookFileCount int           `json:"book_file_count"`
	// BookID is the row the preview describes. It differs from the requested
	// id when that book is a protected original whose library copy is already
	// in place: then it is the copy, LibraryCopyOf names the original that was
	// asked for, and nothing is proposed. A copy that is not in place is a
	// LibraryCopyExistsError, never a rename of the copy.
	BookID        string `json:"book_id"`
	LibraryCopyOf string `json:"library_copy_of,omitempty"`
}

// PreviewService builds a read-only preview of what a single-book organize would do.
type PreviewService struct {
	db Store

	// IsProtectedPath checks whether a file path is protected (e.g. import/iTunes).
	// Set by the server package after construction.
	IsProtectedPath func(string) bool

	// ResolveAuthorAndSeriesNames resolves author and series names from a book.
	// Returns (authorName, seriesName).
	// Set by the server package after construction.
	ResolveAuthorAndSeriesNames func(*database.Book) (string, string)

	// ResolveLibraryCopy maps a protected original to its existing library
	// copy -- the SAME resolver the organize apply uses (see
	// LibraryCopyResolver), so the preview answers what the apply will.
	// Nil means every book previews as itself.
	ResolveLibraryCopy LibraryCopyResolver
}

// NewPreviewService creates a new PreviewService.
func NewPreviewService(db Store) *PreviewService {
	return &PreviewService{
		db: db,
		// Defaults that can be overridden by server package
		IsProtectedPath: func(string) bool { return false },
		ResolveAuthorAndSeriesNames: func(book *database.Book) (string, string) {
			authorName := ""
			if book.Author != nil {
				authorName = book.Author.Name
			}
			seriesName := ""
			if book.Series != nil {
				seriesName = book.Series.Name
			}
			return authorName, seriesName
		},
	}
}

// PreviewOrganize computes all steps without executing them.
func (ops *PreviewService) PreviewOrganize(bookID string) (*PreviewResponse, error) {
	requested, err := ops.db.GetBookByID(bookID)
	if err != nil || requested == nil {
		return nil, fmt.Errorf("audiobook not found: %s", bookID)
	}
	// A protected original with a library copy resolves to the copy. The
	// apply never moves that copy (CheckLibraryCopyInPlace), so neither
	// does the preview propose it.
	book, rerr := ResolveOrganizeSubject(ops.ResolveLibraryCopy, requested)
	if rerr != nil {
		// The apply would refuse the same way; promising a copy here would be
		// a preview the apply does not keep.
		return nil, rerr
	}
	org := NewOrganizer(&config.AppConfig)
	org.SetStore(ops.db) // AuthorID/SeriesID must resolve — see OrganizerStore
	if book.ID != requested.ID {
		return ops.previewLibraryCopy(org, requested, book)
	}
	currentPath := book.FilePath

	// Always fetch book_files — this is the authoritative source for what files
	// belong to this book. We use it for both directory books and single-file books
	// (a single-file book has exactly one book_file entry).
	var bookFiles []database.BookFile
	var activeBookFiles []database.BookFile
	bookFiles, _ = ops.db.GetBookFiles(bookID)
	for _, bf := range bookFiles {
		if bf.FilePath != "" && !bf.Missing {
			activeBookFiles = append(activeBookFiles, bf)
		}
	}

	// Determine whether this is a directory-based (multi-file) book.
	// Prefer book_files count over path extension / os.Stat.
	isDirectoryBook := len(activeBookFiles) > 1 || isDirectoryPath(currentPath)

	// Compute the target path. Directory books use the folder naming pattern only.
	var targetPath string
	if isDirectoryBook {
		targetPath, err = org.GenerateTargetDirPath(book)
	} else {
		targetPath, err = org.GenerateTargetPath(book)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to compute target path: %w", err)
	}

	protected := ops.IsProtectedPath(currentPath)
	alreadyInRoot := libroot.Dir() != "" && pathutil.IsWithin(currentPath, libroot.Dir())
	needsCopy := false
	needsRename := currentPath != targetPath

	// Determine if copy is needed: file is outside the library root
	if !alreadyInRoot {
		needsCopy = true
	}

	// If the file is already at the target, no copy or rename needed
	if currentPath == targetPath {
		needsCopy = false
		needsRename = false
	}

	var steps []PreviewStep

	// Author gate (mirrors PerformOrganize and ReOrganizeInPlace): never
	// propose a rename/copy whose target bakes the "Unknown Author"
	// placeholder into the path. Tag/cover steps below are unaffected.
	authorUnresolved := !org.HasResolvedAuthor(book)
	if authorUnresolved && (needsRename || needsCopy) {
		steps = append(steps, PreviewStep{
			Action:      "warning",
			Description: "Author is unresolved — rename deferred so 'Unknown Author' is not baked into the path. Fetch metadata to resolve the author, then organize will rename this book properly.",
			Warning:     "author_unresolved",
		})
		needsRename = false
		needsCopy = false
	}

	// Step 1: Protected path warning (only for books outside RootDir)
	if protected && !alreadyInRoot {
		if isDirectoryBook && len(activeBookFiles) > 0 {
			steps = append(steps, PreviewStep{
				Action:      "warning",
				Description: fmt.Sprintf("Source is a flat iTunes author directory shared by multiple books. Only the %d files belonging to this book will be copied; the original directory and other books' files will not be modified.", len(activeBookFiles)),
				Warning:     "flat_itunes_directory",
			})
		} else {
			steps = append(steps, PreviewStep{
				Action:      "warning",
				Description: "Source file is in a protected path (import/iTunes). A copy will be created; the original will not be modified.",
				Warning:     "protected_path",
			})
		}
	}

	// Step 2: Copy to library (only for books outside RootDir)
	if needsCopy && !alreadyInRoot {
		if isDirectoryBook && len(activeBookFiles) > 0 {
			// Flat iTunes directory: list the specific files that will be copied
			var fileNames []string
			for _, bf := range activeBookFiles {
				fileNames = append(fileNames, filepath.Base(bf.FilePath))
			}
			desc := fmt.Sprintf("Copy %d file(s) from flat iTunes author directory to library folder", len(activeBookFiles))
			steps = append(steps, PreviewStep{
				Action:      "copy",
				Description: desc,
				From:        currentPath,
				To:          targetPath,
				Files:       fileNames,
			})
		} else {
			desc := "Copy to library folder"
			if protected {
				desc = "Copy from protected source to library folder"
			}
			steps = append(steps, PreviewStep{
				Action:      "copy",
				Description: desc,
				From:        currentPath,
				To:          targetPath,
			})
		}
	}

	// Step 3: Rename — for books already in RootDir that need a path update,
	// or for non-copy cases where the path differs.
	if needsRename && !needsCopy {
		desc := "Rename file"
		if alreadyInRoot {
			desc = "Rename to match updated metadata"
		}
		steps = append(steps, PreviewStep{
			Action:      "rename",
			Description: desc,
			From:        currentPath,
			To:          targetPath,
		})
	}

	// Step 4: Write tags — build the tag map
	authorName, _ := ops.ResolveAuthorAndSeriesNames(book)
	narratorStr := resolveNarratorNames(ops.db, bookID, book)
	tagMeta := BuildTagMetadata(book, authorName, narratorStr)

	if len(tagMeta) > 0 {
		steps = append(steps, PreviewStep{
			Action:      "write_tags",
			Description: "Write metadata tags",
			Tags:        tagMeta,
		})
	}

	// Step 5: Embed cover
	if book.CoverURL != nil && *book.CoverURL != "" {
		steps = append(steps, PreviewStep{
			Action:      "embed_cover",
			Description: "Embed cover art",
			CoverURL:    *book.CoverURL,
		})
	}

	return &PreviewResponse{
		Steps:         steps,
		NeedsCopy:     needsCopy,
		NeedsRename:   needsRename,
		CurrentPath:   currentPath,
		TargetPath:    targetPath,
		IsProtected:   protected,
		HasBookFiles:  len(activeBookFiles) > 0,
		BookFileCount: len(activeBookFiles),
		BookID:        book.ID,
	}, nil
}

// previewLibraryCopy is the preview of a protected original that already has a
// library copy: one info step when the copy is in place, else the refusal the
// apply gives.
func (ops *PreviewService) previewLibraryCopy(org *Organizer, original, libraryCopy *database.Book) (*PreviewResponse, error) {
	files, err := ops.db.GetBookFiles(libraryCopy.ID)
	if err != nil {
		return nil, fmt.Errorf("read the files of library copy %s: %w", libraryCopy.ID, err)
	}
	if err := CheckLibraryCopyInPlace(org, original, libraryCopy, files); err != nil {
		return nil, err
	}
	present := 0
	for _, f := range files {
		if f.FilePath != "" && !f.Missing {
			present++
		}
	}
	return &PreviewResponse{
		Steps: []PreviewStep{{
			Action:      "info",
			Description: fmt.Sprintf("This book is in a protected path, and its library copy (book %s) is already organized. Organize changes nothing.", libraryCopy.ID),
			From:        original.FilePath,
			To:          libraryCopy.FilePath,
		}},
		CurrentPath:   libraryCopy.FilePath,
		TargetPath:    libraryCopy.FilePath,
		HasBookFiles:  present > 0,
		BookFileCount: present,
		BookID:        libraryCopy.ID,
		LibraryCopyOf: original.ID,
	}, nil
}

// isDirectoryPath returns true if the given path looks like a directory.
// It checks the path extension first (no audio extension → likely a directory),
// then falls back to os.Stat if needed.
func isDirectoryPath(path string) bool {
	if path == "" {
		return false
	}
	// Follows supported_extensions: a path ending in a library audio extension
	// is a file, so no stat is needed. With a private list, a .aax or .aiff
	// book fell through to the os.Stat branch — and when the file was missing
	// (the whole point of the repair paths that call this) the stat failed and
	// the book was reported as a directory.
	if config.SupportedExtensionSet().MatchPath(path) {
		return false
	}
	// No audio extension — confirm via stat if path exists
	if info, err := os.Stat(path); err == nil {
		return info.IsDir()
	}
	// Path doesn't exist yet (unlikely in preview) — treat no-ext paths as dirs
	return filepath.Ext(path) == ""
}
