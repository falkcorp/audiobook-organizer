// file: internal/importer/folder.go
// guid: db7ae9c2-c5f5-4c17-bbce-b73998844189

package importer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/appdirs"
	"github.com/falkcorp/audiobook-organizer/internal/audioext"
	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/keyedmutex"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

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
	// ErrFolderBadLink: an audio-named symlink sits in the folder. Link entries
	// are never imported (see listFolderAudio), so the caller must point the
	// request at the real files.
	ErrFolderBadLink = errors.New("folder holds a symlinked audio file")
	// ErrFolderTooManyFiles: more files than one book may hold.
	ErrFolderTooManyFiles = errors.New("folder holds more audio files than one book may have")
	// ErrFolderAlreadyImported: a book already lives at the folder, or a file
	// of it is already a book_file row. The concrete error is a
	// *FolderAlreadyImportedError naming the books.
	ErrFolderAlreadyImported = errors.New("folder is already part of the library")
	// ErrFolderHeld: the folder is still being written (a torrent below 100%
	// owns it or one of its files, or a file was written moments ago while the
	// download client could not be asked). The concrete error is a
	// *FolderHeldError. Nothing was created; retry once the download finishes.
	ErrFolderHeld = errors.New("folder is still downloading")
	// ErrFolderUnreadableAudio: a file's tags and audio both failed to read, the
	// scan's rule for a file it makes no book for. The concrete error is a
	// *FolderUnreadableError.
	ErrFolderUnreadableAudio = errors.New("folder holds audio that cannot be read")
	// ErrFolderChanged: the files are not those ImportFolderRequest.Expect names.
	ErrFolderChanged = errors.New("the folder's files changed since they were looked at")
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
	help := "remove or merge those books first (a soft-deleted or missing owner keeps its row until it is purged)"
	if len(e.Owners) > 0 && !slices.ContainsFunc(e.Owners, func(o FolderOwner) bool { return o.State != "soft_deleted" }) {
		help = "the files belong to a book in the trash: restore that book, or move new files to a folder of their own and import that"
	}
	return fmt.Sprintf("%s: %d file(s) already have book_file rows, held by %s; %s",
		ErrFolderAlreadyImported, e.Files, strings.Join(parts, ", "), help)
}

// Is makes errors.Is(err, ErrFolderAlreadyImported) hold for every owner set.
func (e *FolderAlreadyImportedError) Is(target error) bool { return target == ErrFolderAlreadyImported }

// FolderHeldError is the concrete error behind ErrFolderHeld.
type FolderHeldError struct {
	// Reason is one of the scanner.FolderHold* reasons.
	Reason scanner.FolderHoldReason
	// Paths names a few of the held paths; Count is how many there were.
	Paths []string
	Count int
}

func (e *FolderHeldError) Error() string {
	why := "belongs to a torrent that is still below 100%"
	switch e.Reason {
	case scanner.FolderHoldRecentlyWritten:
		why = "was written within the last few minutes and the download client could not be asked whether it is still downloading"
	case scanner.FolderHoldMissingAudio:
		why = "has a blank stretch where part of the audio never arrived"
	}
	return fmt.Sprintf("%s: %d path(s) %s (%s); nothing was imported, retry once the download has finished",
		ErrFolderHeld, e.Count, why, strings.Join(e.Paths, "; "))
}

// Is makes errors.Is(err, ErrFolderHeld) hold.
func (e *FolderHeldError) Is(target error) bool { return target == ErrFolderHeld }

// FolderUnreadableError is the concrete error behind ErrFolderUnreadableAudio.
type FolderUnreadableError struct {
	// Files names a few of the unreadable files (base names); Count is how many.
	Files []string
	Count int
}

func (e *FolderUnreadableError) Error() string {
	return fmt.Sprintf("%s: %d file(s) have unreadable tags and unreadable audio (%s); nothing was imported, "+
		"they may still be downloading or be damaged", ErrFolderUnreadableAudio, e.Count, strings.Join(e.Files, "; "))
}

// Is makes errors.Is(err, ErrFolderUnreadableAudio) hold.
func (e *FolderUnreadableError) Is(target error) bool { return target == ErrFolderUnreadableAudio }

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
// Organize is the same tri-state as ImportFileRequest.Organize, resolved by
// ShouldOrganize: omitted follows the library's auto_organize setting, an
// explicit value wins in either direction. Like ImportFileRequest.Organize it is
// honored by the HTTP layer only (the handler enqueues library.organize for the
// created book); ImportFolder never organizes and never moves a file.
type ImportFolderRequest struct {
	FolderPath string `json:"folder_path" binding:"required"`
	Organize   *bool  `json:"organize"`
	// Expect is the FolderPlan.Print the person agreed to. A folder whose files
	// are no longer those is refused (ErrFolderChanged). Empty asks nothing.
	Expect string `json:"-"`
}

// ShouldOrganize resolves Organize against the library's auto_organize setting,
// exactly as ImportFileRequest.ShouldOrganize does.
func (r *ImportFolderRequest) ShouldOrganize(autoOrganize bool) bool {
	if r.Organize != nil {
		return *r.Organize
	}
	return autoOrganize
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
	// OrganizeOperationID and OrganizeSkipped are filled by the HTTP layer, never
	// by ImportFolder: the operation queued to organize the book, or the reason
	// none was queued (see ImportFolderRequest.Organize). Both are empty when the
	// request did not resolve to organize.
	OrganizeOperationID string `json:"organize_operation_id,omitempty"`
	OrganizeSkipped     string `json:"organize_skipped,omitempty"`
}

// ImportFolder imports the folder at req.FolderPath as ONE book: one book row
// whose book_file rows are every supported audio file directly in the folder,
// in chapter order. It never organizes and never moves or modifies a file (the
// HTTP layer queues library.organize afterwards when the request, or the
// auto_organize setting, asks for it).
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
//  1. The path must pass roots.Installed().AllowedPath, the gate ImportFile
//     uses (ErrPathNotAllowed), and be a directory. That check answers for the
//     spelling the caller gave (lexically and with its links resolved), but the
//     book and every file row are keyed on the RESOLVED folder, and a library
//     reached through a symlinked root is not spelled under the allow-list once
//     resolved. So the folder is resolved (symlinks followed) and the RESOLVED
//     path is checked against the allow-list again, with the allow-list entries
//     resolved too (the same gate: a path under a root books may read).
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
//     ".alternates" is content and still counts). A symlinked audio file
//     in the folder is refused (ErrFolderBadLink, naming the entry) and is
//     never stored or resolved: a link can be re-pointed after this check. A
//     symlinked sub-folder is only searched for nested audio, and must resolve
//     inside the allow-list or the import is refused (ErrPathNotAllowed).
//  3. At least one file (ErrFolderNoAudio), at most scanner.MaxFolderBookFiles
//     (ErrFolderTooManyFiles).
//  4. Downloads. The folder goes through the scan's own partial-download gate
//     (scanner.HoldFolderBook): a folder, or a file in it, that belongs to a
//     torrent still below 100% (or, when the download client cannot be asked,
//     a file written in the last few minutes), or that has a file with part of
//     its audio missing whatever the client says, is refused whole
//     (*FolderHeldError). A scan skips the held files and imports the rest; one
//     book is every file or none, so this refuses instead.
//  5. Readability. Every file is read once (scanner.ReadFolderFiles: tags,
//     content hash). A file whose tags and audio both fail to read is the scan's
//     "no book for it" rule, and refuses the folder (*FolderUnreadableError).
//  6. Grouping. The files go through the scan's grouping
//     (scanner.GroupFolderFiles, groupFilesIntoBooks). When it makes exactly one
//     book of them its file order is used (chapter positions, "Part 2, Chapter
//     01" after "Part 1, Chapter 12"); when it would split the folder the
//     natural filename order stays, because this endpoint is the explicit
//     statement that the folder is one book. The split is logged.
//  7. Duplicates. If a book is already stored at the folder, or ANY of the
//     files already has a book_file row (any book, any state: live,
//     soft-deleted, retired or dangling), under any spelling of the path (the
//     resolved path, the caller's spelling of the folder, or the same
//     physical file reached through any other path, found by content hash and
//     os.SameFile), the import is refused with
//     *FolderAlreadyImportedError naming the books. Not only live books: the
//     row writer keeps the BookID of a row that already exists at a path, so a
//     file held by a soft-deleted book would stay on that book and the new one
//     would silently come out short. The lookup fails closed while the store
//     cannot answer completely (just after a restart); the caller retries.
//  8. Book metadata comes from metadata.AssembleBookMetadataWith over the
//     folder and the book's first chapter (the folder name, the chapters'
//     agreed title, the folder's author and series evidence), never from one
//     chapter's title tag: when the chapters disagree on a title the folder
//     name wins. The author, series and descriptive fields then go through the
//     same rules as ImportFile (newBookFromMetadata).
//  9. The book is created at the folder, and its rows are made by
//     scanner.CreateFolderBookFiles, the scan's own multi-file creation, given
//     the files in the order step 6 settled (natural filename order unless the
//     scan's grouping proved a chapter order). The track numbers the tags state
//     replace that order only when they are trusted for the book as a whole
//     (all files tagged, no repeats), so a rip with partial or repeated track
//     tags falls back to that order for every file.
//  10. The rows are read back and compared with the files. A shortfall is
//     returned as *FolderImportIncompleteError, never as success. The book is
//     left in place: deleting rows we just wrote is not something this path
//     does on its own.
//
// The book row is built by newBookFromMetadata, so it carries the same library
// state a scan or ImportFile gives a new book (scanner.LibraryStateImported).
//
// Unlike ImportFile no BookVersion is created: a version links ONE book_file
// row, and a scanned multi-file book has none either.
//
// Synchronous. The call returns when the book and its rows exist; there is
// nothing to poll. Reading and hashing the files and the tag read for the title
// are done before the duplicate check, so a refused folder pays for them; in
// exchange the window between the check and the book's creation holds only
// store calls. ctx bounds the download-client lookup and every file read. A retry of a
// call whose answer was lost gets a 409 naming the book the first call made.
//
// Links hold at listing time. A file entry that is a symlink is refused when the
// folder is listed, and nothing the import stores is a link. An entry that is
// swapped for a link AFTER it was listed (or a stored path whose parent is
// re-pointed later) is not detected here: the book_file row names a plain path,
// and what a later reader opens when it follows that path is the reader's to
// check. Enforcing the allow-list on the read side is separate work.
//
// Concurrency. The file reads (the one per-file cost this function can pay in
// parallel; the scan's row loop is sequential) run in a small bounded pool
// (scanner.ReadFolderFiles) into a slice indexed by file, so the result and the
// order of the rows do not depend on scheduling. Imports of one folder are
// serialized; imports of different folders are not.
//
// scanner.SetStore must have been called with the store this service holds (the
// server does), because the scanner's creation path and the folder-name
// evidence read the scanner's store.
func (is *ImportService) ImportFolder(ctx context.Context, req *ImportFolderRequest) (*ImportFolderResponse, error) {
	absDir, realDir, err := openFolder(req.FolderPath)
	if err != nil {
		return nil, err
	}

	// Keyed on the RESOLVED folder: two spellings of one folder (a symlink and
	// its target) share one lock, one duplicate check and one set of stored paths.
	defer folderImportLocks.Lock(realDir)()

	importLog := logger.New("importer")
	files, err := folderFiles(ctx, realDir, importLog)
	if err != nil {
		return nil, err
	}
	if req.Expect != "" {
		if _, print, err := folderPrint(realDir, files); err != nil {
			return nil, err
		} else if print != req.Expect {
			return nil, ErrFolderChanged
		}
	}

	// The slow, read-only work comes BEFORE the duplicate check, so the window
	// between that check and the book's creation holds only store calls.
	hashes, unreadable, err := scanner.ReadFolderFiles(ctx, files, importLog)
	if err != nil {
		return nil, fmt.Errorf("could not read the folder's files: %w", err)
	}
	if len(unreadable) > 0 {
		names := make([]string, 0, len(unreadable))
		for _, f := range unreadable {
			if len(names) == 5 {
				break
			}
			names = append(names, logger.SanitizeLogValue(filepath.Base(f)))
		}
		return nil, &FolderUnreadableError{Files: names, Count: len(unreadable)}
	}

	// The scan's grouping decides the order of the files when it proves them one
	// book; see GroupFolderFiles for why a split does not refuse the import.
	ordered, groupedBooks := scanner.GroupFolderFiles(ctx, files)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if groupedBooks > 1 {
		importLog.Info("folder import of %s: the scan's grouping would make %d books of its %d files; importing them as one book because the folder was named explicitly",
			logger.SanitizeLogValue(realDir), groupedBooks, len(files))
	}
	files = ordered

	meta, err := folderMeta(realDir, files)
	if err != nil {
		return nil, err
	}
	// The tag read is the slow step and takes no context; a request cancelled
	// during it must not go on to the store.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := is.checkFolderUnclaimed(absDir, realDir, files, hashes); err != nil {
		return nil, err
	}

	book, importAuthors, err := is.newBookFromMetadata(meta, realDir)
	if err != nil {
		return nil, err
	}

	created, err := is.createFolderBook(ctx, realDir, book)
	if err != nil {
		return nil, err
	}
	if len(importAuthors) > 1 {
		if err := is.db.SetBookAuthors(created.ID, authorcredit.Credits(created.ID, importAuthors)); err != nil {
			logger.New("importer").Warn("could not record the co-authors of book %s: %s", created.ID, logger.SanitizeLogValue(err.Error()))
		}
	}

	scanner.CreateFolderBookFiles(realDir, files, hashes, importLog)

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

// openFolder is ImportFolder's step 1: path as the caller spelled it, and the
// resolved folder everything else works on.
func openFolder(path string) (absDir, realDir string, err error) {
	absDir, err = roots.Installed().AllowedPath(path)
	if err != nil {
		return "", "", err
	}
	// ValidateUserPath judged the caller's spelling. Everything below works on the
	// resolved folder, which under a symlinked root is not spelled under the
	// allow-list, so the resolved folder is checked against the (resolved)
	// allow-list on its own.
	realDir, err = filepath.EvalSymlinks(absDir)
	if err != nil {
		return "", "", fmt.Errorf("folder not found or inaccessible: %w", err)
	}
	allowed := roots.Installed().IsAllowed
	if !allowed(realDir) {
		return "", "", roots.ErrPathNotAllowed
	}
	// realDir is resolved, absolute and inside the allow-list. Cleaning it as a
	// rooted path is the identity for such a path (it holds no ".." and no
	// doubled separator); it is written this way because it is the form
	// CodeQL's go/path-injection treats as sanitized, which keeps the file-system
	// calls below, and the scanner's they reach, from being reported as taking a
	// user-provided path.
	realDir = filepath.Clean(string(filepath.Separator) + realDir)
	info, err := os.Stat(realDir)
	if err != nil {
		return "", "", fmt.Errorf("folder not found or inaccessible: %w", err)
	}
	if !info.IsDir() {
		return "", "", ErrFolderNotDirectory
	}
	return absDir, realDir, nil
}

// folderFiles is steps 2 to 4: the book's files in natural order, or why the
// folder cannot be imported now.
func folderFiles(ctx context.Context, realDir string, log logger.Logger) ([]string, error) {
	listed, nested, err := listFolderAudio(ctx, realDir, config.SupportedExtensionSet(), roots.Installed().IsAllowed, appdirs.Current(), scanner.MaxFolderBookFiles)
	switch {
	case errors.Is(err, ErrFolderTooManyFiles):
		return nil, err
	case err != nil:
		return nil, fmt.Errorf("could not list the folder: %w", err)
	case nested != "":
		return nil, fmt.Errorf("%w: %s; import the folder that directly holds one book's files",
			ErrFolderNestedAudio, nested)
	case len(listed) == 0:
		return nil, ErrFolderNoAudio
	}
	// The scan's partial-download gate, before any file is read: a folder still
	// being written is refused whole.
	if hold := scanner.HoldFolderBook(ctx, realDir, listed, log); hold != nil {
		return nil, &FolderHeldError{Reason: hold.Reason, Paths: hold.Paths, Count: hold.Count}
	}
	return listed, nil
}

// folderMeta is step 8: what the folder and its files, in chapter order, say
// the book is.
func folderMeta(realDir string, files []string) (metadata.Metadata, error) {
	bm, err := metadata.AssembleBookMetadataWith(realDir, files[0], len(files), 0, scanner.FolderNameEvidence())
	if err != nil {
		return metadata.Metadata{}, fmt.Errorf("failed to assemble metadata: %w", err)
	}
	meta := metadataFromAssembled(bm)
	meta.Title = metadata.ImportedTitle(folderBookTitle(bm, len(files), realDir), "", 0, nil)
	return meta, nil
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
		case metadata.TitleSourceFolder, metadata.TitleSourceTagAgreed:
			return t
		case metadata.TitleSourceTag:
			if fileCount == 1 {
				return t
			}
		}
	}
	return filepath.Base(dir)
}

// listFolderAudio returns the supported audio files directly in dir (a resolved
// path), in natural filename order, and, when a sub-folder at any depth holds
// one, the path of the first such file relative to dir (empty otherwise).
//
// Hidden files and hidden sub-folders (the scanner's own rule,
// pathutil.ShouldSkipDir, which also skips the application's own directories
// but still walks ".alternates") are neither imported nor searched.
//
// Links. A symlinked audio FILE is refused (ErrFolderBadLink, naming the
// entry), wherever it points: the book_file row would store the link's path, and
// a link can be re-pointed after the import is checked, so every later reader
// would follow it wherever it then leads. The scanner skips non-directory links
// for the same reason. Nothing is resolved or stored for such an entry. A
// symlinked sub-FOLDER is only searched for audio (so that nested audio is still
// refused); nothing in it is ever stored, but it must resolve inside the
// allow-list (allowed takes a resolved path) or the listing fails naming the
// entry. A link that is neither audio-named nor a folder is ignored like any
// other non-audio file, and hidden links are skipped like hidden files.
//
// ctx is honoured throughout: before each batch of directory entries and at
// every entry of a sub-folder walk. The listing also stops at the first audio
// file past limit and returns ErrFolderTooManyFiles, so a huge folder is never
// read to the end just to be refused (and sub-folders are then not searched).
func listFolderAudio(ctx context.Context, dir string, exts audioext.Set, allowed func(realPath string) bool, app pathutil.AppDirs, limit int) (files []string, nested string, err error) {
	isAudio := func(name string) bool {
		return !strings.HasPrefix(name, ".") && exts.MatchPath(name)
	}

	d, err := os.Open(dir)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		if cerr := d.Close(); cerr != nil && err == nil {
			files, nested, err = nil, "", cerr
		}
	}()

	type subdir struct{ root, label string }
	var subdirs []subdir
	for {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		// Entries are read in batches so a huge folder is neither read whole
		// before the first check nor read on after the cap is passed.
		entries, rerr := d.ReadDir(256)
		for _, e := range entries {
			name := e.Name()
			full := filepath.Join(dir, name)
			switch {
			case e.Type()&fs.ModeSymlink != 0:
				if strings.HasPrefix(name, ".") {
					continue
				}
				if isAudio(name) {
					return nil, "", fmt.Errorf("%w: %s; link entries are not imported, point the request at the real files",
						ErrFolderBadLink, name)
				}
				target, rerr := filepath.EvalSymlinks(full)
				if rerr != nil {
					continue
				}
				tinfo, rerr := os.Stat(target)
				if rerr != nil || !tinfo.IsDir() {
					continue
				}
				if !allowed(target) {
					return nil, "", fmt.Errorf("%w: %s is a link that resolves outside the allowed directories",
						roots.ErrPathNotAllowed, name)
				}
				subdirs = append(subdirs, subdir{root: target, label: name})
			case e.IsDir():
				if pathutil.ShouldSkipDir(dir, full, app) {
					continue
				}
				subdirs = append(subdirs, subdir{root: full, label: name})
			case isAudio(name):
				files = append(files, full)
				if len(files) > limit {
					return nil, "", errTooManyFiles(limit)
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, "", rerr
		}
	}
	slices.SortFunc(files, util.CompareNatural)

	for _, sub := range subdirs {
		walkErr := filepath.WalkDir(sub.root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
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

// errTooManyFiles is the refusal for a folder holding more audio files than one
// book may. The listing stops at the first file past the limit, so no count of
// the folder is known or claimed.
func errTooManyFiles(limit int) error {
	return fmt.Errorf("%w: more than %d files (a folder this large is a shelf of books, not one book)",
		ErrFolderTooManyFiles, limit)
}

// createFolderBook creates the folder's book row, create-if-absent under the
// scanner's own path stripe (scanner.LockBookPath), the one every creator of a
// book row at a path takes.
//
// folderImportLocks keeps two folder imports apart, but the scanner does not
// take it: a scan that reaches the same folder creates its row under
// LockBookPath alone. checkFolderUnclaimed ran before the folder's metadata was
// assembled and the row was built, so a scan (or anything else that creates a
// row at a path) can land its row in that window. A folder has no file hash to
// fall back on (every hash-duplicate branch is skipped for a directory-shaped
// book), so the path lookup is the only thing between the two writers and two
// rows at one folder. The path is re-read inside the stripe and the row is
// created before it is released: whoever is second sees the first one's row.
// Here that is the same 409 a repeated request gets, naming the book that won.
//
// The stripe is keyed on realDir because that is the FilePath the row is
// created with (newBookFromMetadata(meta, realDir)), so every spelling of the
// folder meets at one lock. It is held for a store read and a store write only.
//
// ctx is checked inside the stripe, right before the write: the metadata
// assembly and the duplicate check before it take no context, and a request
// cancelled while they ran (or while this call waited for the stripe) must not
// leave a book behind.
func (is *ImportService) createFolderBook(ctx context.Context, realDir string, book *database.Book) (*database.Book, error) {
	unlock := scanner.LockBookPath(realDir)
	defer unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raced, err := is.db.GetBookByFilePath(realDir)
	if err != nil {
		return nil, fmt.Errorf("book lookup for the folder failed: %w", err)
	}
	if raced != nil {
		return nil, &FolderAlreadyImportedError{
			Owners: []FolderOwner{{BookID: raced.ID, State: "folder_path"}},
		}
	}
	created, err := is.db.CreateBook(book)
	if err != nil {
		return nil, fmt.Errorf("failed to create book: %w", err)
	}
	return created, nil
}

// checkFolderUnclaimed refuses the import when a book is already stored at the
// folder or any of its files already has a book_file row. See ImportFolder,
// step 7.
//
// Every spelling is asked: the stores key on path strings, so a row written
// through a link and a lookup through its target do not meet (the same hazard
// internal/versions pathSpellings guards). For the folder that is the resolved
// folder and the path the caller gave; for each file it is the file's resolved
// path and the path the caller's spelling of the folder would have given it
// (a file entry is never a link, see listFolderAudio).
//
// Those are the spellings this request can name. A row some other writer stored
// under a spelling of its own (a link into the folder, say) is found the other
// way: by the file's content hash, keeping the rows whose path is the same
// physical file (rowsHoldingSameFile). Same file is a claim; a copy is not.
func (is *ImportService) checkFolderUnclaimed(givenDir, realDir string, files []string, hashes map[string]string) error {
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
		spellings := uniquePaths(f, filepath.Join(givenDir, filepath.Base(f)))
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
		// The same physical file under another spelling: a row stored through a
		// link (or a hard link) of this file holds it though no path above meets
		// it. Rows carrying the file's content hash are the candidates; only one
		// that IS this file (os.SameFile) is a claim. A copy with the same hash
		// is a duplicate for dedup to find, not an owner.
		same, err := is.rowsHoldingSameFile(f, hashes[f])
		if err != nil {
			return err
		}
		for _, r := range same {
			hit = true
			state, err := is.ownerState(r)
			if err != nil {
				return err
			}
			if prev, ok := owners[r.BookID]; !ok || prev == "folder_path" {
				owners[r.BookID] = state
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

// rowsHoldingSameFile returns the rows with the file's content hash whose path
// is the very file at path (same device and inode), however they spell it. A
// file that cannot be hashed has no candidates, and a candidate whose path no
// longer exists is not the file.
func (is *ImportService) rowsHoldingSameFile(path, hash string) ([]database.BookFile, error) {
	if hash == "" {
		return nil, nil
	}
	candidates, err := is.db.BookFilesWithHash(hash)
	if err != nil {
		return nil, fmt.Errorf("book_file hash lookup failed (retry shortly if the server just started): %w", err)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	self, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("could not stat %s: %w", filepath.Base(path), err)
	}
	var out []database.BookFile
	for _, r := range candidates {
		if r.FilePath == "" {
			continue
		}
		if other, err := os.Stat(r.FilePath); err == nil && os.SameFile(self, other) {
			out = append(out, r)
		}
	}
	return out, nil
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
