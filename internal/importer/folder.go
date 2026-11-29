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

	"github.com/falkcorp/audiobook-organizer/internal/appdirs"
	"github.com/falkcorp/audiobook-organizer/internal/audioext"
	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/keyedmutex"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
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
	// ErrFolderBadLink: an audio-named symlink in the folder whose target cannot
	// be resolved. (A link that resolves OUTSIDE the allowed directories is
	// fileops.ErrPathNotAllowed instead.)
	ErrFolderBadLink = errors.New("folder holds an audio link that does not resolve")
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
// ErrFolderImportIncomplete. The book exists in every case; BookID names it.
type FolderImportIncompleteError struct {
	BookID        string
	Want, Written int
	// Err is set when the rows could not be read back at all (Written is then
	// meaningless): the book may well be complete, the caller must look.
	Err error
}

func (e *FolderImportIncompleteError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: book %s was created but its book_file rows could not be read back: %v; it was left in place for inspection",
			ErrFolderImportIncomplete, e.BookID, e.Err)
	}
	return fmt.Sprintf("%s: book %s has %d of %d book_file rows; it was left in place for inspection (the log says why)",
		ErrFolderImportIncomplete, e.BookID, e.Written, e.Want)
}

// Is makes errors.Is(err, ErrFolderImportIncomplete) hold.
func (e *FolderImportIncompleteError) Is(target error) bool {
	return target == ErrFolderImportIncomplete
}

// Unwrap exposes the read-back failure, when there was one.
func (e *FolderImportIncompleteError) Unwrap() error { return e.Err }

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
//     uses (ErrPathNotAllowed), and be a directory. That check is lexical, so
//     the folder is then resolved (symlinks followed) and the RESOLVED path is
//     checked against the allow-list again, with the allow-list entries resolved
//     too. The book and every file row are keyed on the resolved paths.
//  2. Sub-folders. Audio files must sit directly in the folder. If ANY
//     sub-folder, at any depth, holds a supported audio file the import is
//     refused (ErrFolderNestedAudio) and the caller names the leaf folder it
//     means, once per book. This is also what a shelf of books under an author
//     folder looks like, and importing one folder as one book must never
//     swallow the others; a multi-disc layout (CD1/CD2 sub-folders) is refused
//     for the same reason and needs its own explicit option, not a guess.
//     Hidden files (a name starting with ".", such as the "._01.mp3" a Mac
//     leaves on a network share) are not audio files and are neither imported
//     nor counted, and hidden sub-folders are not searched (the scanner's rule;
//     ".alternates" is content and still counts). A symlink in the folder that
//     is audio-named or points at a folder must resolve inside the allow-list or
//     the whole import is refused, naming the entry (ErrPathNotAllowed); it is
//     never skipped silently.
//  3. At least one file (ErrFolderNoAudio), at most scanner.MaxFolderBookFiles
//     (ErrFolderTooManyFiles).
//  4. Duplicates. If a book is already stored at the folder, or ANY of the
//     files already has a book_file row (any book, any state: live,
//     soft-deleted, retired or dangling), under any spelling of the path
//     (the entry, the file it resolves to), the import is refused with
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
// Synchronous. The call returns when the book and its rows exist; there is
// nothing to poll. Hashing and the tag read for the title are done before the
// duplicate check, so a refused folder pays for them; in exchange the window
// between the check and the book's creation holds only store calls. A retry of a
// call whose answer was lost gets a 409 naming the book the first call made.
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
	// ValidateUserPath is lexical: a link inside an allowed directory that
	// points out of it passes. Everything below works on the resolved folder, and
	// the resolved folder is checked against the (resolved) allow-list again.
	realDir, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return nil, fmt.Errorf("folder not found or inaccessible: %w", err)
	}
	importPaths, err := is.db.GetAllImportPaths()
	if err != nil {
		return nil, fmt.Errorf("failed to check allowed paths: %w", err)
	}
	allowed := func(realPath string) bool { return fileops.IsAllowedResolvedPath(realPath, importPaths) }
	if !allowed(realDir) {
		return nil, fileops.ErrPathNotAllowed
	}
	info, err := os.Stat(realDir)
	if err != nil {
		return nil, fmt.Errorf("folder not found or inaccessible: %w", err)
	}
	if !info.IsDir() {
		return nil, ErrFolderNotDirectory
	}

	// Keyed on the RESOLVED folder: two spellings of one folder (a symlink and
	// its target) share one lock, one duplicate check and one set of stored paths.
	defer folderImportLocks.Lock(realDir)()

	listed, nested, err := listFolderAudio(realDir, config.SupportedExtensionSet(), allowed, appdirs.Current())
	if err != nil {
		return nil, fmt.Errorf("could not list the folder: %w", err)
	}
	switch {
	case nested != "":
		return nil, fmt.Errorf("%w: %s; import the folder that directly holds one book's files",
			ErrFolderNestedAudio, nested)
	case len(listed) == 0:
		return nil, ErrFolderNoAudio
	case len(listed) > scanner.MaxFolderBookFiles:
		return nil, fmt.Errorf("%w: %d files, the limit is %d (a folder this large is a shelf of books, not one book)",
			ErrFolderTooManyFiles, len(listed), scanner.MaxFolderBookFiles)
	}
	files := make([]string, len(listed))
	for i, f := range listed {
		files[i] = f.path
	}

	// The slow, read-only work comes BEFORE the duplicate check, so the window
	// between that check and the book's creation holds only store calls.
	hashes := hashFolderFiles(files)
	bm, err := metadata.AssembleBookMetadataWith(realDir, files[0], len(files), 0, scanner.FolderNameEvidence())
	if err != nil {
		return nil, fmt.Errorf("failed to assemble metadata: %w", err)
	}

	if err := is.checkFolderUnclaimed(absDir, realDir, listed); err != nil {
		return nil, err
	}

	meta := metadataFromAssembled(bm)
	meta.Title = folderBookTitle(bm, len(files), realDir)
	book, importAuthors, err := is.newBookFromMetadata(meta, realDir)
	if err != nil {
		return nil, err
	}

	created, err := is.db.CreateBook(book)
	if err != nil {
		return nil, fmt.Errorf("failed to create book: %w", err)
	}
	if len(importAuthors) > 1 {
		if err := is.db.SetBookAuthors(created.ID, authorcredit.Credits(created.ID, importAuthors)); err != nil {
			logger.New("importer").Warn("could not record the co-authors of book %s: %s", created.ID, logger.SanitizeLogValue(err.Error()))
		}
	}

	scanner.CreateFolderBookFiles(realDir, files, hashes, logger.New("importer"))

	rows, err := is.db.GetBookFiles(created.ID)
	if err != nil {
		logger.New("importer").Warn("folder import of %s created book %s but could not read its rows back: %s",
			logger.SanitizeLogValue(realDir), created.ID, logger.SanitizeLogValue(err.Error()))
		return nil, &FolderImportIncompleteError{BookID: created.ID, Want: len(files), Err: err}
	}
	if !rowsCoverFiles(rows, files) {
		logger.New("importer").Warn("folder import of %s created book %s with %d of %d book_file rows",
			logger.SanitizeLogValue(realDir), created.ID, len(rows), len(files))
		return nil, &FolderImportIncompleteError{BookID: created.ID, Want: len(files), Written: len(rows)}
	}

	is.checkDuplicatesAfterImport(created.ID)

	return &ImportFolderResponse{
		ID:             created.ID,
		Title:          created.Title,
		FolderPath:     realDir,
		FileCount:      len(rows),
		Files:          playbackOrder(rows),
		AuthorResolved: created.AuthorID != nil || created.Author != nil,
	}, nil
}

// folderBookTitle is the title of a folder imported as one book. It takes the
// assembled title only when it came from a source that speaks for the whole
// folder: the folder's own parse, or a tag title every chapter shares. Anything
// else (a first chapter's own tag, which the assembly only trusts when it cannot
// check the other chapters, or the first file's name stem) is one chapter's
// name, and the folder's name stands in.
func folderBookTitle(bm *metadata.AssembledMetadata, fileCount int, dir string) string {
	if t := strings.TrimSpace(bm.Title); t != "" {
		switch bm.TitleSource {
		case "folder.Title", "tag.Title(agreed)":
			return t
		case "tag.Title":
			if fileCount == 1 {
				return t
			}
		}
	}
	return filepath.Base(dir)
}

// folderAudio is one audio file of the folder: path is the entry in the folder
// (what the book_file row is keyed on), real the file it resolves to (the same
// path unless the entry is a symlink).
type folderAudio struct{ path, real string }

// listFolderAudio returns the supported audio files directly in dir (a resolved
// path), in natural filename order, and, when a sub-folder at any depth holds
// one, the path of the first such file relative to dir (empty otherwise).
//
// Hidden files and hidden sub-folders (the scanner's own rule,
// pathutil.ShouldSkipDir, which also skips the application's own directories
// but still walks ".alternates") are neither imported nor searched.
//
// Links. An entry that is a symlink is never skipped silently. One that is
// audio-named or points at a folder must resolve, and must resolve inside the
// allow-list (allowed takes a resolved path), or the whole listing fails naming
// the entry: a link out of the allow-list would otherwise pull a file from
// anywhere into the library. A link to a folder is searched like a sub-folder.
// A link that is neither audio-named nor a folder is never read, so it is
// ignored like any other non-audio file.
func listFolderAudio(dir string, exts audioext.Set, allowed func(realPath string) bool, app pathutil.AppDirs) (files []folderAudio, nested string, err error) {
	isAudio := func(name string) bool {
		return !strings.HasPrefix(name, ".") && exts.MatchPath(name)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, "", err
	}
	type subdir struct{ root, label string }
	var subdirs []subdir
	for _, e := range entries {
		name := e.Name()
		full := filepath.Join(dir, name)
		switch {
		case e.Type()&fs.ModeSymlink != 0:
			if strings.HasPrefix(name, ".") {
				continue
			}
			target, rerr := filepath.EvalSymlinks(full)
			var tinfo fs.FileInfo
			if rerr == nil {
				tinfo, rerr = os.Stat(target)
			}
			isDirLink := rerr == nil && tinfo.IsDir()
			if !isDirLink && !isAudio(name) {
				continue
			}
			if rerr != nil {
				return nil, "", fmt.Errorf("%w: %s", ErrFolderBadLink, name)
			}
			if !allowed(target) {
				return nil, "", fmt.Errorf("%w: %s is a link that resolves outside the allowed directories",
					fileops.ErrPathNotAllowed, name)
			}
			if isDirLink {
				subdirs = append(subdirs, subdir{root: target, label: name})
			} else {
				files = append(files, folderAudio{path: full, real: target})
			}
		case e.IsDir():
			if pathutil.ShouldSkipDir(dir, full, app) {
				continue
			}
			subdirs = append(subdirs, subdir{root: full, label: name})
		case isAudio(name):
			files = append(files, folderAudio{path: full, real: full})
		}
	}
	slices.SortFunc(files, func(a, b folderAudio) int { return util.CompareNatural(a.path, b.path) })

	for _, sub := range subdirs {
		walkErr := filepath.WalkDir(sub.root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if p != sub.root && pathutil.ShouldSkipDir(dir, p, app) {
					return filepath.SkipDir
				}
				return nil
			}
			if isAudio(d.Name()) {
				rel, relErr := filepath.Rel(sub.root, p)
				if relErr != nil {
					rel = d.Name()
				}
				nested = filepath.Join(sub.label, rel)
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

// checkFolderUnclaimed refuses the import when a book is already stored at the
// folder or any of its files already has a book_file row. See ImportFolder,
// step 4.
//
// Every spelling is asked: the stores key on path strings, so a row written
// through a link and a lookup through its target do not meet (the same hazard
// internal/versions pathSpellings guards). For the folder that is the resolved
// folder and the path the caller gave; for each file it is the entry, the file
// it resolves to, and the entry as the caller's spelling of the folder would
// have written it. Books this endpoint made are keyed on the resolved paths, so
// any later spelling of the folder finds them; a row some other writer stored
// under a spelling none of these produce cannot be found, as everywhere else.
func (is *ImportService) checkFolderUnclaimed(givenDir, realDir string, files []folderAudio) error {
	owners := map[string]string{}
	claimed := 0

	for _, d := range uniquePaths(realDir, givenDir) {
		atDir, err := is.db.GetBookByFilePath(d)
		if err != nil {
			return fmt.Errorf("book lookup for the folder failed: %w", err)
		}
		if atDir != nil {
			owners[atDir.ID] = "folder_path"
		}
	}

	for _, f := range files {
		spellings := uniquePaths(f.path, f.real, filepath.Join(givenDir, filepath.Base(f.path)))
		hit := false
		for _, sp := range spellings {
			rows, err := database.BookFileRowsAtPathForWrite(is.db, sp)
			if err != nil {
				return fmt.Errorf("book_file lookup failed (retry shortly if the server just started): %w", err)
			}
			for _, r := range rows {
				hit = true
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
		if hit {
			claimed++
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

// uniquePaths is paths without repeats, in order.
func uniquePaths(paths ...string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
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
