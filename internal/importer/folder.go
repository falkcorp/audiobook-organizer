// file: internal/importer/folder.go
// version: 1.0.0
// guid: db7ae9c2-c5f5-4c17-bbce-b73998844189
// last-edited: 2026-11-29

package importer

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/audioext"
	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/keyedmutex"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// folderHashWorkers bounds how many files ImportFolder hashes at once. The
// work is a read of up to 100 MB per file (see scanner.ComputeFileHash) off a
// disk or NAS, so it is I/O-bound: a small fixed number, not NumCPU.
const folderHashWorkers = 4

// folderImportLocks serializes imports of one folder within this process, from
// the duplicate check through the book_file rows, so a doubled request cannot
// pass the check twice and mint two books.
var folderImportLocks keyedmutex.Mutex

// Refusals of ImportFolder. Each is returned before anything is created, and
// each is a property of the folder or the request, not a failure of the
// server; the HTTP layer maps them to 4xx.
var (
	// ErrFolderNotDirectory: the path exists but is a file.
	ErrFolderNotDirectory = errors.New("path is not a directory")
	// ErrFolderNoAudio: no supported audio file sits directly in the folder.
	ErrFolderNoAudio = errors.New("folder holds no supported audio files")
	// ErrFolderNestedAudio: audio sits in a sub-folder. See ImportFolder.
	ErrFolderNestedAudio = errors.New("folder has audio files in sub-folders")
	// ErrFolderTooManyFiles: more files than one book may hold.
	ErrFolderTooManyFiles = errors.New("folder holds more audio files than one book may have")
	// ErrFolderAlreadyImported: a book already lives at the folder, or a file
	// of it is already a book_file row. The concrete error is a
	// *FolderAlreadyImportedError naming the books.
	ErrFolderAlreadyImported = errors.New("folder is already part of the library")
	// ErrFolderImportIncomplete: the book was created but its book_file rows
	// are not all there. The concrete error is a *FolderImportIncompleteError.
	ErrFolderImportIncomplete = errors.New("folder import left the book without all of its files")
)

// FolderOwner is one book that already holds files of an imported folder.
type FolderOwner struct {
	BookID string `json:"book_id"`
	// State is "live", "soft_deleted" (MarkedForDeletion, not yet purged),
	// "missing" (the row's book no longer exists), "retired" (a version row
	// another book holds) or "folder_path" (the book is the one stored at the
	// folder itself, with no row on the file that was looked at).
	State string `json:"state"`
}

// FolderAlreadyImportedError is the concrete error behind
// ErrFolderAlreadyImported.
type FolderAlreadyImportedError struct {
	Owners []FolderOwner
	// Files is how many of the folder's audio files already have a row.
	Files int
}

func (e *FolderAlreadyImportedError) Error() string {
	parts := make([]string, len(e.Owners))
	for i, o := range e.Owners {
		parts[i] = o.BookID + " (" + o.State + ")"
	}
	return fmt.Sprintf("%s: %d file(s) already have book_file rows, held by %s; "+
		"remove or merge those books first (a soft-deleted or missing owner keeps its row until it is purged)",
		ErrFolderAlreadyImported, e.Files, strings.Join(parts, ", "))
}

// Is makes errors.Is(err, ErrFolderAlreadyImported) hold for every owner set.
func (e *FolderAlreadyImportedError) Is(target error) bool { return target == ErrFolderAlreadyImported }

// FolderImportIncompleteError is the concrete error behind
// ErrFolderImportIncomplete.
type FolderImportIncompleteError struct {
	BookID        string
	Want, Written int
}

func (e *FolderImportIncompleteError) Error() string {
	return fmt.Sprintf("%s: book %s has %d of %d book_file rows; it was left in place for inspection (the log says why)",
		ErrFolderImportIncomplete, e.BookID, e.Written, e.Want)
}

// Is makes errors.Is(err, ErrFolderImportIncomplete) hold.
func (e *FolderImportIncompleteError) Is(target error) bool {
	return target == ErrFolderImportIncomplete
}

// ImportFolderRequest is the body of POST /api/v1/import/folder.
//
// There is deliberately no organize flag: the import never organizes. The
// caller organizes afterwards, by book id, as it does after a Deluge discover
// import.
type ImportFolderRequest struct {
	FolderPath string `json:"folder_path" binding:"required"`
}

// ImportFolderFile is one imported file in chapter order.
type ImportFolderFile struct {
	FileName    string `json:"file_name"`
	TrackNumber int    `json:"track_number"`
	DiscNumber  int    `json:"disc_number,omitempty"`
}

// ImportFolderResponse describes the one book ImportFolder created.
type ImportFolderResponse struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	FolderPath string `json:"folder_path"`
	FileCount  int    `json:"file_count"`
	// Files is every book_file row of the book in playback order (disc, then
	// track). It is read back from the store, so it shows what was written.
	Files []ImportFolderFile `json:"files"`
	// AuthorResolved is ImportFileResponse.AuthorResolved: the organizer defers
	// a book without a resolved author, so a caller organizing afterwards
	// should check it first.
	AuthorResolved bool `json:"author_resolved"`
}

// ImportFolder imports the folder at req.FolderPath as ONE book: one book row
// whose book_file rows are every supported audio file directly in the folder,
// in chapter order. It never organizes and never moves or modifies a file.
//
// Why it exists. A multi-file download (a folder of chapter files) used to have
// two routes in, and both lose it: the folder scan groups files into books by
// what their tags say, so chapters that each carry their own title or album tag
// come out as several books with the remaining files orphaned, and ImportFile
// refuses a directory. This is the explicit route: the caller says the folder
// is one book and nothing is inferred from one chapter's title tag.
//
// What it does, in order, with every refusal made BEFORE anything is created:
//
//  1. The path must pass fileops.ValidateUserPath, the allow-list ImportFile
//     uses (ErrPathNotAllowed), and be a directory.
//  2. Sub-folders. Audio files must sit directly in the folder. If ANY
//     sub-folder, at any depth, holds a supported audio file the import is
//     refused (ErrFolderNestedAudio) and the caller names the leaf folder it
//     means, once per book. This is also what a shelf of books under an author
//     folder looks like, and importing one folder as one book must never
//     swallow the others; a multi-disc layout (CD1/CD2 sub-folders) is refused
//     for the same reason and needs its own explicit option, not a guess.
//     Hidden files (a name starting with ".", such as the "._01.mp3" a Mac
//     leaves on a network share) are not audio files and are neither imported
//     nor counted.
//  3. At least one file (ErrFolderNoAudio), at most scanner.MaxFolderBookFiles
//     (ErrFolderTooManyFiles).
//  4. Duplicates. If a book is already stored at the folder, or ANY of the
//     files already has a book_file row (any book, any state: live,
//     soft-deleted, retired or dangling), the import is refused with
//     *FolderAlreadyImportedError naming the books. Not only live books: the
//     row writer keeps the BookID of a row that already exists at a path, so a
//     file held by a soft-deleted book would stay on that book and the new one
//     would silently come out short. The lookup fails closed while the store
//     cannot answer completely (just after a restart); the caller retries.
//  5. Book metadata comes from metadata.AssembleBookMetadataWith over the
//     folder and the book's first chapter (the folder name, the chapters'
//     agreed title, the folder's author and series evidence), never from one
//     chapter's title tag: when the chapters disagree on a title the folder
//     name wins. The author, series and descriptive fields then go through the
//     same rules as ImportFile (newBookFromMetadata).
//  6. The book is created at the folder, and its rows are made by
//     scanner.CreateFolderBookFiles, the scan's own multi-file creation, given
//     the files in natural filename order. The track numbers the tags state
//     replace that order only when they are trusted for the book as a whole
//     (all files tagged, no repeats), so a rip with partial or repeated track
//     tags falls back to natural filename order for every file.
//  7. The rows are read back and compared with the files. A shortfall is
//     returned as *FolderImportIncompleteError, never as success. The book is
//     left in place: deleting rows we just wrote is not something this path
//     does on its own.
//
// Unlike ImportFile no BookVersion is created: a version links ONE book_file
// row, and a scanned multi-file book has none either.
//
// Concurrency. Content hashes (the one per-file cost this function can pay in
// parallel; the scan's row loop is sequential) are computed by a pool of
// folderHashWorkers into a slice indexed by file, so the result and the order
// of the rows do not depend on scheduling. Imports of one folder are
// serialized; imports of different folders are not.
//
// scanner.SetStore must have been called with the store this service holds (the
// server does), because the scanner's creation path and the folder-name
// evidence read the scanner's store.
func (is *ImportService) ImportFolder(req *ImportFolderRequest) (*ImportFolderResponse, error) {
	absDir, err := fileops.ValidateUserPath(is.db, req.FolderPath)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return nil, fmt.Errorf("folder not found or inaccessible: %w", err)
	}
	if !info.IsDir() {
		return nil, ErrFolderNotDirectory
	}

	defer folderImportLocks.Lock(absDir)()

	files, nested, err := listFolderAudio(absDir, config.SupportedExtensionSet())
	if err != nil {
		return nil, fmt.Errorf("could not list the folder: %w", err)
	}
	switch {
	case nested != "":
		return nil, fmt.Errorf("%w: %s; import the folder that directly holds one book's files",
			ErrFolderNestedAudio, nested)
	case len(files) == 0:
		return nil, ErrFolderNoAudio
	case len(files) > scanner.MaxFolderBookFiles:
		return nil, fmt.Errorf("%w: %d files, the limit is %d (a folder this large is a shelf of books, not one book)",
			ErrFolderTooManyFiles, len(files), scanner.MaxFolderBookFiles)
	}

	if err := is.checkFolderUnclaimed(absDir, files); err != nil {
		return nil, err
	}

	bm, err := metadata.AssembleBookMetadataWith(absDir, files[0], len(files), 0, scanner.FolderNameEvidence())
	if err != nil {
		return nil, fmt.Errorf("failed to assemble metadata: %w", err)
	}
	meta := metadataFromAssembled(bm)
	if strings.TrimSpace(meta.Title) == "" {
		meta.Title = filepath.Base(absDir)
	}
	book, importAuthors, err := is.newBookFromMetadata(meta, absDir)
	if err != nil {
		return nil, err
	}

	hashes := hashFolderFiles(files)

	created, err := is.db.CreateBook(book)
	if err != nil {
		return nil, fmt.Errorf("failed to create book: %w", err)
	}
	if len(importAuthors) > 1 {
		if err := is.db.SetBookAuthors(created.ID, authorcredit.Credits(created.ID, importAuthors)); err != nil {
			logger.New("importer").Warn("could not record the co-authors of book %s: %s", created.ID, logger.SanitizeLogValue(err.Error()))
		}
	}

	scanner.CreateFolderBookFiles(absDir, files, hashes, logger.New("importer"))

	rows, err := is.db.GetBookFiles(created.ID)
	if err != nil {
		return nil, fmt.Errorf("book %s was created but its book_file rows could not be read back: %w", created.ID, err)
	}
	if !rowsCoverFiles(rows, files) {
		logger.New("importer").Warn("folder import of %s created book %s with %d of %d book_file rows",
			logger.SanitizeLogValue(absDir), created.ID, len(rows), len(files))
		return nil, &FolderImportIncompleteError{BookID: created.ID, Want: len(files), Written: len(rows)}
	}

	is.checkDuplicatesAfterImport(created.ID)

	return &ImportFolderResponse{
		ID:             created.ID,
		Title:          created.Title,
		FolderPath:     absDir,
		FileCount:      len(rows),
		Files:          playbackOrder(rows),
		AuthorResolved: created.AuthorID != nil || created.Author != nil,
	}, nil
}

// listFolderAudio returns the supported audio files directly in dir, in natural
// filename order, and, when a sub-folder at any depth holds one, the path of
// the first such file relative to dir (empty otherwise). Hidden files are
// skipped. Sub-folder links are not followed.
func listFolderAudio(dir string, exts audioext.Set) (files []string, nested string, err error) {
	isAudio := func(name string) bool {
		return !strings.HasPrefix(name, ".") && exts.MatchPath(name)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, "", err
	}
	var subdirs []string
	for _, e := range entries {
		if e.IsDir() {
			subdirs = append(subdirs, filepath.Join(dir, e.Name()))
			continue
		}
		if isAudio(e.Name()) {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	slices.SortFunc(files, util.CompareNatural)

	for _, sub := range subdirs {
		walkErr := filepath.WalkDir(sub, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && isAudio(d.Name()) {
				rel, relErr := filepath.Rel(dir, p)
				if relErr != nil {
					rel = p
				}
				nested = rel
				return fs.SkipAll
			}
			return nil
		})
		if walkErr != nil {
			return nil, "", walkErr
		}
		if nested != "" {
			break
		}
	}
	return files, nested, nil
}

// checkFolderUnclaimed refuses the import when a book is already stored at dir
// or any of files already has a book_file row. See ImportFolder, step 4.
func (is *ImportService) checkFolderUnclaimed(dir string, files []string) error {
	owners := map[string]string{}
	claimed := 0

	atDir, err := is.db.GetBookByFilePath(dir)
	if err != nil {
		return fmt.Errorf("book lookup for the folder failed: %w", err)
	}
	if atDir != nil {
		owners[atDir.ID] = "folder_path"
	}

	for _, f := range files {
		rows, err := database.BookFileRowsAtPathForWrite(is.db, f)
		if err != nil {
			return fmt.Errorf("book_file lookup failed (retry shortly if the server just started): %w", err)
		}
		if len(rows) == 0 {
			continue
		}
		claimed++
		for _, r := range rows {
			state, err := is.ownerState(r)
			if err != nil {
				return err
			}
			// The strongest claim wins when one book holds several rows.
			if prev, ok := owners[r.BookID]; !ok || prev == "folder_path" {
				owners[r.BookID] = state
			}
		}
	}
	if len(owners) == 0 {
		return nil
	}
	ids := make([]string, 0, len(owners))
	for id := range owners {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := &FolderAlreadyImportedError{Files: claimed}
	for _, id := range ids {
		out.Owners = append(out.Owners, FolderOwner{BookID: id, State: owners[id]})
	}
	return out
}

// ownerState says what kind of claim a book_file row is.
func (is *ImportService) ownerState(row database.BookFile) (string, error) {
	if row.Retired {
		return "retired", nil
	}
	owner, err := is.db.GetBookByID(row.BookID)
	if err != nil {
		return "", fmt.Errorf("owner lookup for book %s failed: %w", row.BookID, err)
	}
	switch {
	case owner == nil:
		return "missing", nil
	case owner.MarkedForDeletion != nil && *owner.MarkedForDeletion:
		return "soft_deleted", nil
	}
	return "live", nil
}

// hashFolderFiles computes scanner.ComputeFileHash for every file with at most
// folderHashWorkers reads at once. The result maps a path to its hash; a file
// that could not be hashed is absent, and the row writer hashes it itself.
func hashFolderFiles(files []string) map[string]string {
	sums := make([]string, len(files))
	var g errgroup.Group
	g.SetLimit(folderHashWorkers)
	for i, f := range files {
		g.Go(func() error {
			if h, err := scanner.ComputeFileHash(f); err == nil {
				sums[i] = h
			}
			return nil
		})
	}
	_ = g.Wait() // workers never return an error
	out := make(map[string]string, len(files))
	for i, f := range files {
		if sums[i] != "" {
			out[f] = sums[i]
		}
	}
	return out
}

// rowsCoverFiles reports whether rows hold exactly one row per file.
func rowsCoverFiles(rows []database.BookFile, files []string) bool {
	if len(rows) != len(files) {
		return false
	}
	have := make(map[string]int, len(rows))
	for _, r := range rows {
		have[r.FilePath]++
	}
	for _, f := range files {
		if have[f] != 1 {
			return false
		}
	}
	return true
}

// playbackOrder lists rows by disc, then track, then file name.
func playbackOrder(rows []database.BookFile) []ImportFolderFile {
	sorted := slices.Clone(rows)
	slices.SortStableFunc(sorted, func(a, b database.BookFile) int {
		if a.DiscNumber != b.DiscNumber {
			return a.DiscNumber - b.DiscNumber
		}
		if a.TrackNumber != b.TrackNumber {
			return a.TrackNumber - b.TrackNumber
		}
		return util.CompareNatural(a.FilePath, b.FilePath)
	})
	out := make([]ImportFolderFile, len(sorted))
	for i, r := range sorted {
		out[i] = ImportFolderFile{FileName: filepath.Base(r.FilePath), TrackNumber: r.TrackNumber, DiscNumber: r.DiscNumber}
	}
	return out
}
