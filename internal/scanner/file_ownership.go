// file: internal/scanner/file_ownership.go
// guid: f938af2f-e090-48ab-b6b0-c89267a7adbf

package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audioext"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/util"
	"github.com/oklog/ulid/v2"
)

// errAppendFrozenITunes: a staged arrival whose owner (or whose new files) are
// in the hands-off iTunes tree. iTunes owns that tree and the book's track
// list; the scanner does not grow it.
var errAppendFrozenITunes = errors.New("the book's files are in the iTunes-managed tree; nothing is appended there")

// errFileOwnedByOtherBook is what saveBookToDatabase returns, beside an
// *ownershipSkip, when the scanned book was NOT saved because its files belong
// to another book. It is not a failure: callers test for it with errors.Is and
// then skip everything that would otherwise run against the saved row --
// book_file creation, chapters, the scan-cache stamp and AI nomination. Until
// 2026-09-28 the skip returned nil, and every one of those steps then ran
// against whatever book the path lookups resolved to, which was the OWNER: its
// NeedsRescan was cleared, its chapters were rewritten and an AI parse was
// queued for it on every scan.
//
// The error is only the signal. The per-book record (owners, reason, the files
// to append) travels in the ownershipSkip returned beside it, never inside the
// error: a file list unpacked out of a wrapped error with errors.As carried the
// error's book-id text with it, and CodeQL (go/path-injection, alerts #2022 and
// #1651) took the whole list as tainted by the time it reached hashing.
var errFileOwnedByOtherBook = errors.New("scanned files already belong to another book")

// errFileHashBlocked is what saveBookToDatabase returns, beside an
// *ownershipSkip, when the scanned file's content hash is on the block list.
// Until 2026-12-04 the blocked branch returned (nil, nil), which every caller
// reads as "saved": the worker then ran its by-path follow-ups (the book_file
// row, chapters, the scan-cache stamp and its NeedsRescan clear) against
// whatever book the path lookups found, and a blocked file at a path another
// book holds had that book's flag cleared and its chapters written. A blocked
// file is not saved and nothing may run for it; callers test with isSaveSkip.
var errFileHashBlocked = errors.New("scanned file's content hash is on the block list")

// isSaveSkip reports whether err is one of saveBookToDatabase's not-saved
// signals (errFileOwnedByOtherBook, errFileHashBlocked, errFrozenITunesNew):
// the record returned beside it says why, and no by-path follow-up may run for
// the book.
func isSaveSkip(err error) bool {
	return errors.Is(err, errFileOwnedByOtherBook) || errors.Is(err, errFileHashBlocked) ||
		errors.Is(err, errFrozenITunesNew)
}

// ownershipSkip is the per-book record of an ownership skip.
type ownershipSkip struct {
	Path   string
	Owners []string
	Reason string
	// AppendTo, when set, is the one book the scanned files belong to, and
	// Unowned are the scanned files it does not have rows for yet: the caller
	// appends them (appendScannedFilesToOwner) instead of creating a book.
	AppendTo string
	Unowned  []string
	// trashedFiles are the files left alone because only trashed books have
	// rows on them. newFiles (no row anywhere) and changedFiles (they do not
	// fit their record, see trashedClaim) are the ones of that group a person
	// may want to look at: they can be new audio.
	trashedFiles           int
	newFiles, changedFiles []string
	// held are arrivals not appended to AppendTo: it has them already, or seems
	// to (holdRepeats).
	held []heldArrival
	// owner and ownFiles are set when every arrival was held back: the scanned
	// files that are the owner's own. They were in the skipped group only because
	// of the arrivals, and are still to be read (ownFilesBook).
	owner    string
	ownFiles []string
	// copyKept is set when the file is a copy of the owner's, whose entry keeps
	// its own path (scanner.go, the promotion of a copy in the library root).
	copyKept bool
	// hold is set when the scanned files were a new book the library seems to
	// have (known_copies.go); heldFiles are its files.
	hold      bookHold
	heldFiles []string
	// scanned are the files of the scanned book, set by the worker (skipOf).
	scanned []string
	// frozen is set when the file is in the iTunes-managed tree and nothing lists
	// it: only the import paths decide that.
	frozen bool
	// blocked is set when a person put the file's content on the block list.
	blocked bool
}

// plainTrash reports a skip that needs nobody's attention: every file is a
// trashed book's, as it was recorded.
func (s *ownershipSkip) plainTrash() bool {
	return s.trashedFiles > 0 && len(s.newFiles)+len(s.changedFiles) == 0
}

// fileOwnershipVerdict is checkFileOwnership's answer.
type fileOwnershipVerdict struct {
	// skip is true when saving this scanned book would mint a NEW book over
	// files another book already owns, or overlay another book.
	skip bool
	// owners are the live books that own at least one scanned file, sorted,
	// for the log line.
	owners []string
	// reason says which shape was refused.
	reason string
	// appendTo / unowned: a staged arrival. See checkFileOwnership step 3.
	appendTo string
	unowned  []string
	// sameBook is the live book that owns every scanned file, all of its
	// present rows among them (step 3's rescan of the same book), on a
	// proceed verdict; "" otherwise. A segment list whose first file changed
	// (a re-sorted chapter order, or a first file whose row is marked
	// Missing) is not at that book's path, and
	// saveBookToDatabase holds the folder parse against this row
	// (lookupScanExisting).
	sameBook string
	// regroup is set on a skip whose scanned group spans more than one
	// existing unit: files owned by several books, a group with files only
	// retired rows claim, or a group laid over a book at its first file that
	// owns none of its files. It maps every scanned file to the one book
	// that owns it (the counting rule of step 3) or to "" when no book or
	// more than one does. groupFilesIntoBooks hands such a group back to the
	// existing books, one book per owner (deferGroupsToOwnership).
	regroup map[string]string
	// ownerPaths, set with regroup, is each owning book's stored FilePath:
	// the lookup key a book handed back keeps when it is one of its files.
	ownerPaths map[string]string
	// trashedFiles, newFiles, changedFiles: see ownershipSkip.
	trashedFiles           int
	newFiles, changedFiles []string
	// claims is what trashed books recorded of the files, set when only such
	// books own them.
	claims map[string][]trashedClaim
	// byFile, set on a skip by who owns the files, is who has a record of each
	// (readRefusedAsOwners).
	byFile map[string]fileClaims
}

// asSkip is the record of the skip this verdict asks for; the caller returns it
// beside errFileOwnedByOtherBook.
func (v fileOwnershipVerdict) asSkip(path string) *ownershipSkip {
	return &ownershipSkip{Path: path, Owners: v.owners, Reason: v.reason, AppendTo: v.appendTo, Unowned: v.unowned,
		trashedFiles: v.trashedFiles, newFiles: v.newFiles, changedFiles: v.changedFiles}
}

// scannedFilesOf returns the files a scanned Book would claim: its segment
// list, its own path for a single-file book, or -- for a directory-shaped book
// (no segment list, FilePath is a folder) -- the audio files of that folder the
// scan claimed (Book.directoryFiles: the walk's list, which leaves out files of
// an unfinished download). A directory book with no such list is enumerated
// from the folder, the way createBookFilesForBookWithAudio enumerates it when
// it is given none.
func scannedFilesOf(book *Book) ([]string, error) {
	if len(book.SegmentFiles) > 0 {
		return book.SegmentFiles, nil
	}
	if len(book.directoryFiles) > 0 {
		return book.directoryFiles, nil
	}
	if book.FilePath == "" {
		return nil, nil
	}
	info, err := os.Stat(book.FilePath)
	if err != nil || !info.IsDir() {
		return []string{book.FilePath}, nil
	}
	entries, err := os.ReadDir(book.FilePath)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", book.FilePath, err)
	}
	audioExts := make(map[string]bool, len(config.AppConfig.SupportedExtensions))
	for _, ext := range config.AppConfig.SupportedExtensions {
		audioExts[ext] = true
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if path := filepath.Join(book.FilePath, e.Name()); audioExts[strings.ToLower(filepath.Ext(e.Name()))] && !audioext.IsScratch(path) && !takenOffItsBook(getStore(), path, e, logger.New("scanner")) {
			files = append(files, path)
		}
	}
	return files, nil
}

// ownerState is what checkFileOwnership learned about one owning book ID.
type ownerState int

const (
	ownerGone        ownerState = iota // dangling row: the book no longer exists
	ownerLive                          // a live book
	ownerSoftDeleted                   // in the trash, not yet purged, or merged away (isPutAway)
)

// checkFileOwnership decides whether saveBookToDatabase may treat book as a
// book at all, by asking who already owns its files.
//
// Until 2026-09-28 the only "already known?" question the scan asked was
// GetBookByFilePath, which reads the book-path index and nothing else. A
// chapter file of a multi-file book is NOT at any book's path -- it is one of
// that book's book_file rows -- so a scan that emitted the chapter on its own
// (a flat directory over the size cap, a leading-number-only consolidation
// miss) imported it as a brand-new book. Auto-organize then moved the file to
// the new book's target path, and the owning book's row was left pointing at
// a file that no longer existed. Prod held ~26,600 such fragment books.
//
// The decision, in order:
//
//  1. A single-file or directory-shaped book already at book.FilePath is an
//     update of that book: proceed, the upsert below handles it exactly as
//     before. A segment-list book gets no such shortcut, because its FilePath
//     is only its first file: the hit can be fragment #1 of a folder whose
//     chapters were imported as separate books, and the new grouping must not
//     be overlaid onto it.
//  2. Collect the owners of every scanned file. A row whose book no longer
//     exists is dangling and owns nothing. A soft-deleted owner is ignored
//     when any scanned file has a LIVE owner (the live book is the claim that
//     matters; the soft-deleted one is on its way out), and counts otherwise
//     (so a scan does not resurrect, as a new book, files the user deleted).
//     When every owner is soft-deleted the scanned book is skipped, whatever
//     the shape: see trashedOwnersVerdict.
//  3. Proceed when no file is owned (a genuinely new book) or exactly one book
//     owns every scanned file and all of its present (non-Missing) rows are
//     among them -- the rescan of the same book. In both cases the book the
//     save would UPDATE, the one at book.FilePath, must be nil or that owner:
//     otherwise the save would overlay the scanned grouping onto a different
//     book (fragment #1 of a folder whose fragments never got rows).
//  4. A staged arrival: exactly one live owner, every one of its present rows
//     is among the scanned files, and the remaining scanned files have no
//     rows at all. That is the owner, grown -- a download that was scanned
//     half-written. The verdict names the owner and the new files, and the
//     caller appends rows for them instead of creating a book. Not when the
//     owner is hidden and a listed book is stored there (listedBookInFrontOf).
//     A RETIRED row (a version another book holds, database.BookFile.Retired)
//     is not an owner and never reaches this step: it is collected per file,
//     apart from the claim tally, and a scanned file whose only claims are
//     retired rows skips the whole scanned book (see retiredOnlyVerdict). It is
//     never read as "owned by the holder", which is what would otherwise make
//     the scan the holder's rescan (sameBook) or grow the holder with the
//     retired file (appendTo).
//  5. Everything else is a fragment and is skipped: files owned by a
//     different book, owned files mixed with unowned ones in any other shape,
//     files owned by several books. When the skipped group spans more than one
//     existing unit (several owners, a retired-only file, a book at the first
//     file owning none of the files), the verdict also carries regroup, the
//     owner of each file, so the grouping can be handed back to those books
//     before any save (deferGroupsToOwnership).
//
// A store error is returned, never read as "unowned": the caller fails closed.
func checkFileOwnership(book *Book) (fileOwnershipVerdict, error) {
	store := getStore()
	if store == nil || book == nil {
		return fileOwnershipVerdict{}, nil
	}
	if book.handBack.whole {
		return ownRecordsVerdict(store, book)
	}
	segmentList := len(book.SegmentFiles) > 1
	atPath, err := store.GetBookByFilePath(book.FilePath)
	if err != nil {
		return fileOwnershipVerdict{}, fmt.Errorf("book lookup for %s: %w", book.FilePath, err)
	}
	// A segment list is the one shape whose FilePath is merely its first file;
	// every other shape's FilePath names the whole book.
	if !segmentList && atPath != nil {
		// A retired shell at the path is not "this same book": its files live
		// on as retired rows under another book, so a rescan of the shell's own
		// path must still be judged by who claims the scanned files. The
		// full check below skips a file only retired rows claim, where the
		// shortcut would let the scan mint a second, live row on it.
		shell, serr := isRetiredShell(store, atPath.ID)
		if serr != nil {
			return fileOwnershipVerdict{}, fmt.Errorf("retired versions of book %s: %w", atPath.ID, serr)
		}
		if !shell {
			if !isPutAway(atPath) {
				return directoryBookArrivals(store, book, atPath)
			}
			// The path of a trashed or merged-away book is left alone, whether
			// it has rows for the files or not, and also when a live book owns
			// them: what follows a save finds its book by path, and would write
			// to the one put away.
			v, err := verdictByOwners(store, book, atPath)
			if err != nil || v.skip {
				return v, err
			}
			if book.handBack.bookID != "" {
				return fileOwnershipVerdict{}, nil // refuseHandedBackPart answers
			}
			return trashedPathVerdict(book, atPath)
		}
	}
	return verdictByOwners(store, book, atPath)
}

// verdictByOwners is steps 2 to 5 of checkFileOwnership: the verdict on book by
// who owns its files. atPath is the book stored at book.FilePath, or nil.
func verdictByOwners(store scannerStore, book *Book, atPath *database.Book) (verdict fileOwnershipVerdict, err error) {
	segmentList := len(book.SegmentFiles) > 1
	files, err := scannedFilesOf(book)
	if err != nil {
		return fileOwnershipVerdict{}, err
	}
	if len(files) == 0 {
		return fileOwnershipVerdict{}, nil
	}

	scanned := make(map[string]struct{}, len(files))
	for _, f := range files {
		scanned[f] = struct{}{}
	}

	state := make(map[string]ownerState)    // bookID -> what it is
	ownerPaths := make(map[string]string)   // bookID -> its stored FilePath
	fileOwners := make(map[string][]string) // scanned file -> owning book IDs (live or soft-deleted)
	retired := make(map[string][]retiredClaim)
	claims := make(map[string][]trashedClaim)
	trashedAt := make(map[string]time.Time) // trashed bookID -> when it was trashed
	anyLive := false
	for f := range scanned {
		rows, err := database.BookFileRowsAtPath(store, f)
		if err != nil {
			return fileOwnershipVerdict{}, fmt.Errorf("book_file lookup for %s: %w", f, err)
		}
		seen := make(map[string]struct{}, len(rows))
		for _, r := range rows {
			if r.Retired {
				// BookFileRowsAtPath is the complete lookup and returns a
				// retired version under its holder. It is a claim on the file
				// but not an owner: kept apart so it can neither make the
				// holder the owner nor count as a second owning book.
				retired[f] = append(retired[f], retiredClaim{holder: r.BookID, versionID: r.VersionID})
				continue
			}
			if _, dup := seen[r.BookID]; dup {
				continue
			}
			seen[r.BookID] = struct{}{}
			st, known := state[r.BookID]
			if !known {
				b, err := store.GetBookByID(r.BookID)
				if err != nil {
					return fileOwnershipVerdict{}, fmt.Errorf("owner lookup %s for %s: %w", r.BookID, f, err)
				}
				if b != nil {
					ownerPaths[r.BookID] = b.FilePath
				}
				switch {
				case b == nil:
					st = ownerGone
				case isPutAway(b):
					st = ownerSoftDeleted
					if at := b.TrashedAt(); at != nil {
						trashedAt[r.BookID] = *at
					}
				default:
					st = ownerLive
				}
				state[r.BookID] = st
			}
			if st == ownerGone {
				continue // dangling row: its book is gone, so it owns nothing
			}
			if st == ownerLive {
				anyLive = true
			} else {
				claims[f] = append(claims[f], trashedClaim{bookID: r.BookID, size: r.FileSize, trashedAt: trashedAt[r.BookID], duration: knownSeconds(r.Duration)})
			}
			fileOwners[f] = append(fileOwners[f], r.BookID)
		}
	}

	defer func() {
		if !verdict.skip {
			return
		}
		verdict.byFile = make(map[string]fileClaims, len(scanned))
		for f := range scanned {
			var c fileClaims
			for _, id := range fileOwners[f] {
				if state[id] == ownerLive {
					c.live = append(c.live, id)
				} else {
					c.trashed = append(c.trashed, id)
				}
			}
			for _, r := range retired[f] {
				c.retired = append(c.retired, r.holder)
			}
			verdict.byFile[f] = c
		}
	}()

	if v, ok := retiredOnlyVerdict(scanned, fileOwners, retired); ok {
		v.regroup, v.ownerPaths = ownerOfEachFile(scanned, fileOwners, state, anyLive), ownerPaths
		return v, nil
	}

	owned := make(map[string]int)
	var unowned []string
	softOnly := 0 // files whose only owners are soft-deleted books that are being ignored
	for f := range scanned {
		counted := 0
		for _, id := range fileOwners[f] {
			if anyLive && state[id] == ownerSoftDeleted {
				continue
			}
			owned[id]++
			counted++
		}
		if counted == 0 {
			if len(fileOwners[f]) > 0 {
				softOnly++
			}
			unowned = append(unowned, f)
		}
	}
	slices.SortFunc(unowned, util.CompareNatural)

	overlays := func(ownerID string) bool {
		return segmentList && atPath != nil && atPath.ID != ownerID
	}

	if len(owned) == 0 {
		if overlays("") {
			return fileOwnershipVerdict{skip: true, owners: []string{atPath.ID},
				reason:  "another book already sits at this group's first file; the group would overwrite it",
				regroup: ownerOfEachFile(scanned, fileOwners, state, anyLive), ownerPaths: ownerPaths}, nil
		}
		return fileOwnershipVerdict{}, nil
	}
	owners := make([]string, 0, len(owned))
	for id := range owned {
		owners = append(owners, id)
	}
	slices.Sort(owners)

	if !anyLive {
		v := trashedOwnersVerdict(owners, unowned, len(scanned), claims)
		if len(owners) > 1 {
			// Still handed back per owner: the parts of trashed owners are
			// refused, a file that is a rowless live book of its own is read.
			v.regroup, v.ownerPaths = ownerOfEachFile(scanned, fileOwners, state, anyLive), ownerPaths
		}
		return v, nil
	}

	if len(owners) > 1 {
		return fileOwnershipVerdict{skip: true, owners: owners, reason: "files are owned by several books",
			regroup: ownerOfEachFile(scanned, fileOwners, state, anyLive), ownerPaths: ownerPaths}, nil
	}

	// One owner. It is this same book only when every one of its PRESENT rows
	// is among the scanned files; one flagged Missing whose file is gone is not
	// expected there (flaggedGone). Any present row outside the scanned set
	// means the scanned files are a piece of a larger book.
	ownerID := owners[0]
	rows, err := store.GetBookFiles(ownerID)
	if err != nil {
		return fileOwnershipVerdict{}, fmt.Errorf("book_files of owner %s: %w", ownerID, err)
	}
	for _, r := range rows {
		if _, ok := scanned[r.FilePath]; !ok && !flaggedGone(r.Missing, r.FilePath) {
			return fileOwnershipVerdict{skip: true, owners: owners,
				reason: "the files are part of a larger book that owns other files too"}, nil
		}
	}

	if len(unowned) == 0 {
		if overlays(ownerID) {
			return fileOwnershipVerdict{skip: true, owners: []string{ownerID, atPath.ID},
				reason: "a different book sits at this group's first file than the one owning its files"}, nil
		}
		return fileOwnershipVerdict{sameBook: ownerID}, nil
	}

	// Staged arrival: the owner is whole inside the scanned set and the rest
	// of the scanned files are new. Only files with NO rows qualify: a file
	// held by a soft-deleted book is left to that book, not reassigned by an
	// upsert, and a soft-deleted owner is never grown.
	if softOnly == 0 {
		front, err := listedBookInFrontOf(store, ownerID, files)
		if err != nil {
			return fileOwnershipVerdict{}, err
		}
		if front != "" {
			return fileOwnershipVerdict{skip: true, owners: []string{ownerID, front},
				reason: "new files arrived for a hidden version, but a listed book is stored at their path"}, nil
		}
		return fileOwnershipVerdict{skip: true, owners: owners, appendTo: ownerID, unowned: unowned,
			reason: fmt.Sprintf("%d new file(s) arrived for an already-imported book; appending them to it", len(unowned))}, nil
	}
	return fileOwnershipVerdict{skip: true, owners: owners,
		reason: "some files are owned by another book and some are not"}, nil
}

// trashedClaim is what a trashed book's row says about a file.
type trashedClaim struct {
	bookID    string
	size      int64     // 0 when the row has none, which is common for old rows
	trashedAt time.Time // zero when not recorded
	duration  int       // in seconds, 0 when it was never measured
}

// fits reports whether the file on disk can be the recorded one: it has the
// recorded size or, without one, was not written after the book was trashed.
func (c trashedClaim) fits(info os.FileInfo) bool {
	if c.size > 0 {
		return info.Size() == c.size
	}
	return c.trashedAt.IsZero() || !info.ModTime().After(c.trashedAt)
}

// trashedOwnersVerdict skips a scanned book whose only owners are in the trash.
//
// Until 2026-12-25 a group that was exactly one trashed book's files proceeded:
// it was saved onto that book when the book's stored path was the scanned one,
// and minted a NEW live book otherwise (a book stored at its folder, or at a
// path it has left). That book got no book_file row either, since the row
// writer keeps the owner of a row already at the path: it was listed and could
// not be played.
//
// Files nobody has a row for are skipped with the group. They may be new audio
// or a leftover of the trashed book, and a book made of them alone would be
// neither; the skip counts them so that a person can decide. The same goes for
// a file that does not fit its record (trashedClaim.fits): it can be other
// audio, or the recorded audio after a tag write. Its length tells the two apart
// where both are known (releaseReplacedPaths).
func trashedOwnersVerdict(owners, unowned []string, scanned int, claims map[string][]trashedClaim) fileOwnershipVerdict {
	v := fileOwnershipVerdict{skip: true, owners: owners, trashedFiles: scanned - len(unowned), newFiles: unowned, claims: claims}
	for f, recorded := range claims {
		info, err := os.Stat(f)
		if err == nil && !slices.ContainsFunc(recorded, func(c trashedClaim) bool { return c.fits(info) }) {
			v.changedFiles = append(v.changedFiles, f)
		}
	}
	slices.SortFunc(v.changedFiles, util.CompareNatural)
	v.reason = fmt.Sprintf("left alone: %d file(s) belong to a trashed or merged-away book", v.trashedFiles)
	if n := len(v.newFiles); n > 0 {
		v.reason += fmt.Sprintf("; %d new file(s) beside them were not imported: %s (move them to a folder of their own to import them)", n, pathList(v.newFiles))
	}
	if n := len(v.changedFiles); n > 0 {
		v.reason += fmt.Sprintf("; %d file(s) changed since they were recorded and may be other audio; not imported: %s", n, pathList(v.changedFiles))
	}
	return v
}

// trashedPathVerdict skips a scanned book at the path of a trashed book none of
// whose rows name the files. The path is the record then, with the book's own
// size and the time it was trashed.
//
// Until 2026-12-25 the scan updated the trashed book here. It stayed in the
// trash, but its fields were written on every scan.
func trashedPathVerdict(book *Book, atPath *database.Book) (fileOwnershipVerdict, error) {
	files, err := scannedFilesOf(book)
	if err != nil {
		return fileOwnershipVerdict{}, err
	}
	claims := map[string][]trashedClaim{}
	if len(files) == 1 && files[0] == atPath.FilePath {
		c := trashedClaim{bookID: atPath.ID, duration: knownSeconds(atPath.Duration)}
		if atPath.FileSize != nil {
			c.size = *atPath.FileSize
		}
		if at := atPath.TrashedAt(); at != nil {
			c.trashedAt = *at
		}
		claims[files[0]] = []trashedClaim{c}
	}
	return trashedOwnersVerdict([]string{atPath.ID}, nil, len(files), claims), nil
}

// maxHeldPathsPerSkip bounds the paths one log line names.
const maxHeldPathsPerSkip = 50

func pathList(paths []string) string {
	if n := len(paths) - maxHeldPathsPerSkip; n > 0 {
		return strings.Join(paths[:maxHeldPathsPerSkip], "; ") + fmt.Sprintf("; and %d more", n)
	}
	return strings.Join(paths, "; ")
}

// ownerOfEachFile maps every scanned file to the one book that owns it under
// checkFileOwnership's counting rule (a soft-deleted owner does not count when
// any scanned file has a live owner), or to "" when no book does or more than
// one does. A file only retired rows claim has no owner here.
func ownerOfEachFile(scanned map[string]struct{}, fileOwners map[string][]string, state map[string]ownerState, anyLive bool) map[string]string {
	out := make(map[string]string, len(scanned))
	for f := range scanned {
		owner, n := "", 0
		for _, id := range fileOwners[f] {
			if anyLive && state[id] == ownerSoftDeleted {
				continue
			}
			owner = id
			n++
		}
		if n != 1 {
			owner = ""
		}
		out[f] = owner
	}
	return out
}

// isRetiredShell reports whether bookID is a book some retired version was
// retired out of that still holds retired rows: a trashed or merged shell whose
// files now live as retired rows under another book. A store that cannot say
// fails the check, and the caller fails closed.
//
// It counts rows (database.RetiredRowsHeldFor), not versions. A retired
// version that UnretireBookFiles emptied stays Status=retired with zero rows,
// on purpose: undo.CheckVersionCreateCurrent needs the status to delete it when
// the retire is reverted, and the retire apply adopts an empty retired version
// of its own op (retiredRun.emptyRetiredVersion). Such a version is a record of
// a retire that no longer stands, not a claim on any file, so it must not make
// the book a shell. The count is the one the restore and purge guards
// (RefuseRetiredShell) make, so the scanner and those guards agree on what a
// shell is. A PebbleStore answers it from one snapshot
// (CountRetiredRowsHeldFor): an idx:bv:from: prefix seek that ends the call for
// almost every book (it has no retired versions), and for a real shell one
// scan of each holder's rows that decodes only the retired flag and version id
// of each, not the row (a row carries up to 230 KB of raw AcoustID
// fingerprint). Nothing is cached across calls: a retire apply running beside
// the scan can change the answer, and a stale "not a shell" would let the
// scanner touch a book the guards refuse.
func isRetiredShell(store any, bookID string) (bool, error) {
	held, err := database.RetiredRowsHeldFor(store, bookID)
	if err != nil {
		return false, err
	}
	return held > 0, nil
}

// retiredClaim is one retired version's claim on a scanned file: the live
// book holding it and the version row.
type retiredClaim struct {
	holder    string
	versionID string
}

// retiredOnlyVerdict skips the scanned book when any of its files is claimed
// only by retired rows. Such a file is a former file of a trashed or merged
// book that now lives on as a retired version of another book: importing it
// again would mint a new book for content the library already holds, and
// treating it as the holder's own file would grow or rescan the holder with a
// file it deliberately keeps out of its live track list. A file that ALSO has
// a non-retired claim (fileOwners) ignores its retired rows, since the live
// claim is the one the ownership rules below judge. The files are examined in
// natural order so the logged holder is stable. ok is false when no file is
// retired-only.
func retiredOnlyVerdict(scanned map[string]struct{}, fileOwners map[string][]string, retired map[string][]retiredClaim) (fileOwnershipVerdict, bool) {
	var only []string
	for f := range scanned {
		if len(fileOwners[f]) == 0 && len(retired[f]) > 0 {
			only = append(only, f)
		}
	}
	if len(only) == 0 {
		return fileOwnershipVerdict{}, false
	}
	slices.SortFunc(only, util.CompareNatural)
	first := retired[only[0]][0]
	holders := make([]string, 0, len(only))
	for _, f := range only {
		for _, c := range retired[f] {
			if !slices.Contains(holders, c.holder) {
				holders = append(holders, c.holder)
			}
		}
	}
	slices.Sort(holders)
	reason := fmt.Sprintf("retired version of book %s (version %s)", first.holder, first.versionID)
	if len(only) > 1 {
		reason = fmt.Sprintf("%s; %d of the scanned files are retired versions", reason, len(only))
	}
	return fileOwnershipVerdict{skip: true, owners: holders, reason: reason}, true
}

// directoryBookArrivals handles a single-file or directory-shaped scanned book
// that is already at its path: an update of that book, which proceeds -- except
// that for a DIRECTORY book, audio files in its folder that no book has a row
// for are a staged arrival (checkFileOwnership step 4, directory shape).
// createBookFilesForBookWithAudio returns as soon as the book has any rows, so without
// this those files never got rows. Files another book claims are left to it.
func directoryBookArrivals(store scannerStore, book *Book, atPath *database.Book) (fileOwnershipVerdict, error) {
	info, err := os.Stat(book.FilePath)
	if err != nil || !info.IsDir() {
		return fileOwnershipVerdict{}, nil
	}
	rows, err := store.GetBookFiles(atPath.ID)
	if err != nil {
		return fileOwnershipVerdict{}, fmt.Errorf("book_files of %s: %w", atPath.ID, err)
	}
	if len(rows) == 0 {
		return fileOwnershipVerdict{}, nil // createBookFilesForBookWithAudio mints them all
	}
	have := make(map[string]bool, len(rows))
	for _, r := range rows {
		have[r.FilePath] = true
	}
	files, err := scannedFilesOf(book)
	if err != nil {
		return fileOwnershipVerdict{}, err
	}
	var unowned []string
	for _, f := range files {
		if have[f] {
			continue
		}
		owners, err := database.BookFileRowsAtPath(store, f)
		if err != nil {
			return fileOwnershipVerdict{}, fmt.Errorf("book_file lookup for %s: %w", f, err)
		}
		if len(owners) == 0 {
			unowned = append(unowned, f)
		}
	}
	if len(unowned) == 0 {
		return fileOwnershipVerdict{}, nil
	}
	front, err := listedBookInFrontOf(store, atPath.ID, files)
	if err != nil {
		return fileOwnershipVerdict{}, err
	}
	if front != "" {
		return fileOwnershipVerdict{skip: true, owners: []string{atPath.ID, front},
			reason: "new files arrived for a hidden version, but a listed book is stored at their path"}, nil
	}
	slices.SortFunc(unowned, util.CompareNatural)
	return fileOwnershipVerdict{skip: true, owners: []string{atPath.ID}, appendTo: atPath.ID, unowned: unowned,
		reason: fmt.Sprintf("%d new file(s) arrived in the folder of an already-imported book; appending them to it", len(unowned))}, nil
}

// inFrozenITunes reports whether a book with rows, or a file that arrived for
// it, is in the hands-off iTunes tree (errAppendFrozenITunes).
func inFrozenITunes(rows []database.BookFile, files []string) bool {
	return slices.ContainsFunc(files, pathutil.UnderFrozenITunesTree) ||
		slices.ContainsFunc(rows, func(r database.BookFile) bool { return pathutil.UnderFrozenITunesTree(r.FilePath) })
}

// appendScannedFilesToOwner writes book_file rows for files that arrived after
// ownerID was imported. createBookFilesForBookWithAudio cannot do this: it returns as
// soon as the book has ANY rows (a rescan must not rebuild rows whose tag
// positions were judged at import), so without this a book first scanned
// mid-download kept the first batch of files forever and every later scan
// skipped the rest as fragments.
//
// Track numbering: the new files are judged on their own tags exactly as an
// import is (applyTagPositionsIfTrusted). Tag positions are kept only when
// none collides with a (disc, track) an existing row already holds; otherwise
// every new file gets a positional number after the owner's highest track, in
// natural filename order. Existing rows are renumbered only when the file names
// say that a new file plays before one of them (renumberByName).
//
// The caller then re-synthesizes the owner's chapters from all its rows
// (resynthesizeChaptersAfterAppend) and re-arms its NeedsRescan so the next
// scan re-reads the grown book. The totals are recomputed by the upsert.
func appendScannedFilesToOwner(ctx context.Context, ownerID string, files []string, knownHashes map[string]string, scanLog logger.Logger) (int, error) {
	store := getStore()
	if store == nil || len(files) == 0 {
		return 0, nil
	}
	existing, err := store.GetBookFiles(ownerID)
	if err != nil {
		return 0, fmt.Errorf("book_files of %s: %w", ownerID, err)
	}
	if inFrozenITunes(existing, files) {
		return 0, errAppendFrozenITunes
	}
	type slot struct{ disc, track int }
	taken := make(map[slot]bool, len(existing))
	maxTrack := 0
	for _, r := range existing {
		taken[slot{r.DiscNumber, r.TrackNumber}] = true
		maxTrack = max(maxTrack, r.TrackNumber)
	}

	bfs := make([]*database.BookFile, 0, len(files))
	placements := make([]metadata.TagPlacement, 0, len(files))
	present := make([]bool, 0, len(files))
	for i, f := range files {
		var size int64
		fi, statErr := os.Stat(f)
		if statErr == nil {
			size = fi.Size()
		}
		bf := &database.BookFile{
			ID:               ulid.Make().String(),
			BookID:           ownerID,
			FilePath:         f,
			OriginalFilename: filepath.Base(f),
			Format:           strings.TrimPrefix(strings.ToLower(filepath.Ext(f)), "."),
			FileSize:         size,
			TrackNumber:      maxTrack + i + 1,
		}
		placements = append(placements, readScannedFileTagsAndHash(bf, f, knownHashes[f], scanLog))
		bfs = append(bfs, bf)
		present = append(present, statErr == nil)
	}
	applyTagPositionsIfTrusted(bfs, placements, ownerID, scanLog)
	placeOnDiscFolders(bfs, placements, existing)
	collides := false
	for _, bf := range bfs {
		if taken[slot{bf.DiscNumber, bf.TrackNumber}] {
			collides = true
			break
		}
	}
	if collides {
		for i, bf := range bfs {
			bf.TrackNumber, bf.DiscNumber, bf.TrackCount, bf.DiscCount = maxTrack+i+1, 0, 0, 0
		}
	}
	renumbered := renumberByName(existing, bfs, maxTrack)
	rows := make([]database.ScannedBookFile, len(bfs))
	for i, bf := range bfs {
		rows[i] = database.ScannedBookFile{File: bf, Present: present[i]}
	}
	if err := takeOrphanRows(store, ownerID, files, scanLog); err != nil {
		return 0, fmt.Errorf("append %d file(s) to %s: %w", len(rows), ownerID, err)
	}
	written, err := upsertScannedRows(store, rows)
	if err != nil {
		return 0, fmt.Errorf("append %d file(s) to %s: %w", len(rows), ownerID, err)
	}
	// The new rows are written first. Until the last of these is, two rows claim
	// one track, and readers then go by the numbered names, so a run that dies
	// here leaves the book in the right order too.
	for i := range renumbered {
		track := renumbered[i].TrackNumber
		if _, err := store.ModifyBookFile(ownerID, renumbered[i].ID, func(f *database.BookFile) error { f.TrackNumber = track; return nil }); err != nil {
			scanLog.Warn("scan: new file(s) of book %s play before %s, but its track number could not be updated: %v",
				logger.SanitizeLogValue(ownerID), logger.SanitizeLogValue(filepath.Base(renumbered[i].FilePath)), err)
			break
		}
	}
	moveListenersAfterAppend(store, ownerID, existing, scanLog)
	// The upsert sets BookID to the book each row really is on: a row another
	// book gained at that path meanwhile stays there and is not an append.
	n := 0
	for _, r := range written {
		if r.File.BookID == ownerID {
			n++
		}
	}
	if n < len(bfs) {
		scanLog.Warn("scan: %d of %d new file(s) for book %s already have a record on another book and stay there",
			len(bfs)-n, len(bfs), logger.SanitizeLogValue(ownerID))
	}
	scanRunCountersFrom(ctx).stagedAppended.Add(int64(n))
	return n, nil
}

// renumberByName numbers a grown book by its file names when "Part 1" arrives
// after "Part 2". Files without usable numbers of their own are numbered in the
// order they arrive, which puts Part 1 behind Part 2.
//
// It acts only when every number in the book is such a position: the new files
// follow maxTrack, and the existing rows are 1, 2, 3 in the order of their
// names. All names together must be a numbered sequence, because "Epilogue.mp3"
// says nothing about order. bfs are renumbered in place, and the existing rows
// whose number changes are returned.
func renumberByName(existing []database.BookFile, bfs []*database.BookFile, maxTrack int) []database.BookFile {
	if len(existing) == 0 || maxTrack != len(existing) {
		return nil
	}
	all := slices.Clone(existing)
	byName := func(a, b database.BookFile) int { return util.CompareNatural(a.FilePath, b.FilePath) }
	slices.SortFunc(all, byName)
	for i, r := range all {
		if r.DiscNumber != 0 || r.TrackNumber != i+1 {
			return nil
		}
	}
	for i, bf := range bfs {
		if bf.DiscNumber != 0 || bf.TrackNumber != maxTrack+i+1 {
			return nil
		}
		all = append(all, *bf)
	}
	if slices.IsSortedFunc(all, byName) || !database.FileNamesAreNumbered(all) {
		return nil
	}
	slices.SortFunc(all, byName)
	track := make(map[string]int, len(all))
	for i, r := range all {
		track[r.ID] = i + 1
	}
	for _, bf := range bfs {
		bf.TrackNumber = track[bf.ID]
	}
	var changed []database.BookFile
	for _, r := range existing {
		if r.TrackNumber != track[r.ID] {
			r.TrackNumber = track[r.ID]
			changed = append(changed, r)
		}
	}
	return changed
}

// moveListenersAfterAppend keeps everyone at the place they were listening to
// when files were added in front of it. before are the rows the book had.
func moveListenersAfterAppend(store scannerStore, bookID string, before []database.BookFile, scanLog logger.Logger) {
	after, err := store.GetBookFiles(bookID)
	if err == nil {
		timeline, known := merge.NewTimeline(before, after)
		switch {
		case !timeline.Moved():
		case !known:
			var listened bool
			if listened, err = merge.BookHasCarryableUserState(store, bookID); listened {
				err = errors.New("the length of a file is unknown")
			}
		default:
			err = merge.MoveTimeline(store, bookID, timeline)
		}
	}
	if err != nil {
		scanLog.Warn("scan: listening positions of book %s not moved after files were added in front: %v", logger.SanitizeLogValue(bookID), err)
	}
}

// OwnershipSkips accumulates the scanned books one scan run did not import
// because their files belong to another book. It is the durable per-book
// record the Info-level process log used to be: the first
// MaxFileFailureSamples are written to the OPERATION log at warn with the
// path, the owners and the reason as structured attrs, and a summary line at
// the end carries the total.
type OwnershipSkips struct {
	mu      sync.Mutex
	total   int
	samples []ownershipSkip
	// trashedListed counts the plain-trash skips listed so far. They have a cap
	// of their own: every scan meets the whole trash again, and it would push
	// the skips that need attention out of the operation log.
	trashedListed int
	left          LeftAlone
	// heldListed counts the arrivals listed so far (listHeld).
	heldListed int
}

// LeftAlone counts the files a scan did not import on purpose, by reason, for
// the run's result.
type LeftAlone struct {
	// Files are files of trashed books.
	Files int
	// Repeats are arrivals not added to a book that has the same audio already.
	// Lookalikes only look like one of its files and can be new audio.
	Repeats, Lookalikes int
	// Copies are copies in the library folder of a book stored elsewhere. The
	// book keeps its own path.
	Copies int
	// New books not imported: CopyBooks have the content of listed ones,
	// HiddenBooks and TrashedBooks that of books the library does not list, and
	// AlikeBooks only look like a listed one. All but the first can be missed by
	// someone.
	CopyBooks, HiddenBooks, TrashedBooks, AlikeBooks int
	// LoosePieces are files not imported as a book each: they read as pieces of
	// one. StubBooks are entries with one file or none not filled up, since the
	// library lists the book whole elsewhere.
	LoosePieces, StubBooks int
	// NewHeld are files without any row that the scan read as one book with
	// such files. ChangedHeld are those of Files that no longer fit their row.
	// Neither is imported, and either can be new audio.
	NewHeld, ChangedHeld int
	// Held names the files that can be new audio, at most
	// MaxFileFailureSamples.
	Held []string
}

// Any reports whether anything was left alone.
func (t LeftAlone) Any() bool {
	return t.Files+t.Repeats+t.Lookalikes+t.Copies+t.books() > 0
}

func (t LeftAlone) books() int {
	return t.CopyBooks + t.HiddenBooks + t.TrashedBooks + t.AlikeBooks + t.LoosePieces + t.StubBooks
}

// LeftAlone is the tally so far.
func (c *OwnershipSkips) LeftAlone() LeftAlone {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.left
	t.Held = slices.Clone(t.Held)
	return t
}

// RecordHeld counts the arrivals of e that were not added to its book and lists
// each while under the sample cap. The other arrivals of e were added, so the
// scanned book itself is no skip.
func (c *OwnershipSkips) RecordHeld(scanLog logger.Logger, e *ownershipSkip) {
	for _, h := range e.held {
		c.mu.Lock()
		if h.unsure {
			c.left.Lookalikes++
			if len(c.left.Held) < MaxFileFailureSamples {
				c.left.Held = append(c.left.Held, h.path)
			}
		} else {
			c.left.Repeats++
		}
		c.heldListed++
		listed := c.heldListed <= MaxFileFailureSamples
		c.mu.Unlock()
		if !listed {
			scanLog.Debug("scan: not added to book %s (not listed in the op log): %s", e.AppendTo, h)
			continue
		}
		level, msg := slog.LevelInfo, "scan: not added, the book has this file already"
		if h.unsure {
			level, msg = slog.LevelWarn, "scan: not added, it looks like a file the book has; import the file by hand to add it"
		}
		// Not "file_path": see Record.
		logger.LogWithAttrs(scanLog, level, msg, slog.String("held_path", h.path), slog.String("like", h.like),
			slog.String("why", h.why), slog.String("book", e.AppendTo))
	}
}

// recordHeldBook counts a new book that was not imported. The operation log
// lists the first ones of each kind; every one is in the process log.
func (c *OwnershipSkips) recordHeldBook(scanLog logger.Logger, e *ownershipSkip) {
	c.mu.Lock()
	n := map[bookHold]*int{holdCopy: &c.left.CopyBooks, holdHidden: &c.left.HiddenBooks,
		holdTrashed: &c.left.TrashedBooks, holdAlike: &c.left.AlikeBooks,
		holdPieces: &c.left.LoosePieces, holdStub: &c.left.StubBooks}[e.hold]
	*n++
	listed := *n <= MaxFileFailureSamples
	if e.hold != holdCopy && len(c.left.Held) < MaxFileFailureSamples {
		c.left.Held = append(c.left.Held, e.Path)
	}
	c.mu.Unlock()
	if !listed {
		defaultLog.Info("scan: not imported %s: %s (books %s)", logger.SanitizeLogValue(e.Path), e.Reason, strings.Join(e.Owners, ","))
		return
	}
	level := slog.LevelWarn
	if e.hold == holdCopy {
		level = slog.LevelInfo
	}
	logger.LogWithAttrs(scanLog, level, "scan: new files not imported, the library has this audio or seems to",
		slog.String("file_path", e.Path), slog.Int("files", len(e.heldFiles)),
		slog.String("owners", strings.Join(e.Owners, ",")), slog.String("reason", e.Reason))
}

// Record counts e and lists it in scanLog while under the sample cap.
func (c *OwnershipSkips) Record(scanLog logger.Logger, e *ownershipSkip) {
	if scanLog == nil {
		scanLog = logger.New("scanner")
	}
	if len(e.held) > 0 {
		c.RecordHeld(scanLog, e)
		return
	}
	c.mu.Lock()
	c.total++
	if e.copyKept {
		c.left.Copies++
	}
	if e.hold != holdNone {
		c.mu.Unlock()
		c.recordHeldBook(scanLog, e)
		return
	}
	c.left.Files += e.trashedFiles
	c.left.NewHeld += len(e.newFiles)
	c.left.ChangedHeld += len(e.changedFiles)
	for _, held := range [][]string{e.newFiles, e.changedFiles} {
		c.left.Held = append(c.left.Held, held[:min(len(held), MaxFileFailureSamples-len(c.left.Held))]...)
	}
	listed := false
	if e.plainTrash() {
		c.trashedListed++
		listed = c.trashedListed <= MaxFileFailureSamples
	} else if len(c.samples) < MaxFileFailureSamples {
		c.samples = append(c.samples, *e)
		listed = true
	}
	c.mu.Unlock()
	if listed && e.plainTrash() {
		// Not "file_path": the import dialog lists every line with that key as
		// an error, and this is none.
		logger.LogWithAttrs(scanLog, slog.LevelInfo, "scan: left alone, belongs to a trashed book",
			slog.String("trashed_path", e.Path),
			slog.String("owners", strings.Join(e.Owners, ",")),
			slog.Int("files", e.trashedFiles))
		return
	}
	if listed {
		logger.LogWithAttrs(scanLog, slog.LevelWarn, "scan: book not imported, see reason (its files belong to another book, its content is blocked or retired, or it is an unlisted iTunes file)",
			slog.String("file_path", e.Path),
			slog.String("owners", strings.Join(e.Owners, ",")),
			slog.String("reason", e.Reason))
		return
	}
	scanLog.Debug("scan: book not imported (not listed in the op log) %s: %s (owners %s)",
		e.Path, e.Reason, strings.Join(e.Owners, ","))
}

// Total is the number of skips recorded, listed or not.
func (c *OwnershipSkips) Total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

// ReportSummary writes one warn line when any book was skipped.
func (c *OwnershipSkips) ReportSummary(scanLog logger.Logger) {
	c.mu.Lock()
	total, listed := c.total-c.left.books(), len(c.samples)+min(c.trashedListed, MaxFileFailureSamples)
	trashed, fresh, changed := c.left.Files, c.left.NewHeld, c.left.ChangedHeld
	repeats, alike, copies := c.left.Repeats, c.left.Lookalikes, c.left.Copies
	held := c.left
	c.mu.Unlock()
	if held.books() > 0 {
		level := slog.LevelInfo
		if held.books() > held.CopyBooks {
			level = slog.LevelWarn
		}
		logger.LogWithAttrs(scanLog, level,
			fmt.Sprintf("scan summary: %d new book(s) not imported, they are copies of listed books; %d whose audio only a hidden book has; %d whose audio only a trashed book has; %d that look like a listed book; %d loose file(s) that look like pieces of one book; %d entries with one file or none not filled up, the book is listed whole elsewhere. An import by hand adds all but the first kind",
				held.CopyBooks, held.HiddenBooks, held.TrashedBooks, held.AlikeBooks, held.LoosePieces, held.StubBooks),
			slog.Int("books_copy", held.CopyBooks), slog.Int("books_only_hidden", held.HiddenBooks),
			slog.Int("books_only_trashed", held.TrashedBooks), slog.Int("books_lookalike", held.AlikeBooks),
			slog.Int("files_loose_pieces", held.LoosePieces), slog.Int("books_stub", held.StubBooks))
	}
	if repeats+alike+copies > 0 {
		level := slog.LevelInfo
		if alike > 0 {
			level = slog.LevelWarn
		}
		logger.LogWithAttrs(scanLog, level,
			fmt.Sprintf("scan summary: %d new file(s) not added, their book has them already; %d more look like a file their book has and were held back; %d copies in the library folder of books stored elsewhere, which keep their path", repeats, alike, copies),
			slog.Int("files_repeated", repeats),
			slog.Int("files_lookalike", alike),
			slog.Int("copies_kept_apart", copies))
	}
	if total == 0 {
		return
	}
	if trashed > 0 {
		level := slog.LevelInfo
		if fresh+changed > 0 {
			level = slog.LevelWarn
		}
		logger.LogWithAttrs(scanLog, level,
			fmt.Sprintf("scan summary: %d file(s) left alone, they belong to trashed books; %d new file(s) held back, read as one book with them; %d of them changed since they were recorded", trashed, fresh, changed),
			slog.Int("files_trashed_book", trashed),
			slog.Int("files_new_beside_trashed", fresh),
			slog.Int("files_changed_trashed", changed))
	}
	logger.LogWithAttrs(scanLog, slog.LevelWarn,
		fmt.Sprintf("scan summary: %d scanned book(s) not imported because their files already belong to another book, their content is blocked or retired, or they are unlisted iTunes files; %d listed individually", total, listed),
		slog.Int("books_skipped_owned", total),
		slog.Int("books_listed", listed))
}

// handleOwnershipSkip is the one place a worker deals with a saveBook result
// that is an ownership skip: se is the record saveBook returned beside
// errFileOwnedByOtherBook. It returns false when se is nil (the caller handles
// err as a failure). For a skip it performs the staged-arrival append
// when the verdict asked for one, records the skip, and returns true: the
// caller must then run NOTHING else for this book.
//
// A failed append is a failure of this book, not a skip: it is counted for the
// run summary and recorded in failures (the op's file-failure list), because
// the new files stay unimported until a later scan manages it.
func handleOwnershipSkip(ctx context.Context, se *ownershipSkip, skips *OwnershipSkips, failures *FileFailures, knownHashes map[string]string, scanLog logger.Logger) bool {
	if se == nil {
		return false
	}
	files := se.scanned
	if se.AppendTo != "" {
		owner := se.AppendTo
		n, aerr := 0, holdRepeats(ctx, se, knownHashes)
		if aerr == nil && len(se.Unowned) == 0 {
			se.setOwnFiles(owner, files, scanLog)
			// Nothing is decided about the own files, so they are not noted: one
			// that then cannot be read keeps its folder in the next scan.
			noteHeldSkip(ctx, se)
			noteSkip(ctx, se, slices.DeleteFunc(slices.Clone(files), func(f string) bool { return slices.Contains(se.ownFiles, f) }))
			if skips != nil {
				skips.Record(scanLog, se)
			}
			return true
		}
		if aerr == nil {
			n, aerr = appendScannedFilesToOwner(ctx, se.AppendTo, se.Unowned, knownHashes, scanLog)
		}
		switch {
		case errors.Is(aerr, errAppendFrozenITunes):
			se.Reason = fmt.Sprintf("%d new file(s) arrived for an already-imported book in the iTunes-managed tree; they are not appended (iTunes owns that tree)", len(se.Unowned))
			noteHeldSkip(ctx, se)
			noteSkip(ctx, se, files)
			if skips != nil {
				skips.Record(scanLog, se)
			}
		case aerr != nil:
			scanRunCountersFrom(ctx).appendFailed.Add(1)
			reason := fmt.Sprintf("could not append %d newly arrived file(s) to book %s: %v", len(se.Unowned), se.AppendTo, aerr)
			if failures != nil {
				failures.Record(scanLog, FileFailure{Path: se.Path, Stage: FileFailureStageSave, Reason: reason})
			} else {
				scanLog.Warn("scan: %s", reason)
			}
		default:
			scanLog.Info("scan: appended %d newly arrived file(s) to book %s (%s)", n, se.AppendTo, logger.SanitizeLogValue(se.Path))
			resynthesizeChaptersAfterAppend(ctx, se.AppendTo, se.Unowned, scanLog)
			rearmOwnerForRescan(se.AppendTo, scanLog)
			noteHeldSkip(ctx, se)
			if skips != nil && len(se.held) > 0 {
				skips.RecordHeld(scanLog, se)
			}
		}
		return true
	}
	noteHeldSkip(ctx, se)
	noteSkip(ctx, se, files)
	if skips != nil {
		skips.Record(scanLog, se)
	}
	return true
}

// setOwnFiles records which of files are owner's.
func (s *ownershipSkip) setOwnFiles(owner string, files []string, scanLog logger.Logger) {
	rows, err := getStore().GetBookFiles(owner)
	if err != nil {
		scanLog.Warn("scan: could not list the files of book %s, so they were not read: %v", owner, err)
		return
	}
	s.owner = owner
	for _, f := range files {
		if slices.ContainsFunc(rows, func(r database.BookFile) bool { return !r.Retired && r.FilePath == f }) {
			s.ownFiles = append(s.ownFiles, f)
		}
	}
}

// ownFilesBook is the owner's own files of the skipped group as a book of their
// own, or nil when the skip left none to read. Until 2026-12-29 they were skipped
// with the copies beside them: a changed file was never read again, and a rescan
// flag on the book never cleared, for as long as a copy lay there (issue 5986).
// They are judged from the start, as if the copies were not there. A book
// stored at its folder is read as that folder, which keeps its path.
func (s *ownershipSkip) ownFilesBook(group *Book) *Book {
	if s == nil || len(s.ownFiles) == 0 || len(s.ownFiles) >= len(s.scanned) {
		return nil
	}
	stored := map[string]string{}
	if b, err := getStore().GetBookByID(s.owner); err == nil && b != nil {
		stored[s.owner] = b.FilePath
	}
	folder := stored[s.owner]
	if folder != "" && !slices.ContainsFunc(s.ownFiles, func(f string) bool { return filepath.Dir(f) != folder }) {
		return &Book{FilePath: folder, Format: group.Format, SourceImportPath: group.SourceImportPath,
			directoryFiles: s.ownFiles, besideHeld: true}
	}
	// Also for a group that is a folder: no book is found there then.
	files := *group
	files.SegmentFiles = s.scanned
	owners := make(map[string]string, len(s.ownFiles))
	for _, f := range s.ownFiles {
		owners[f] = s.owner
	}
	parts, _, err := splitGroupByOwner(&files, owners, stored, func(string) (string, error) { return "", nil })
	if err != nil || len(parts) != 1 {
		return nil
	}
	own := &parts[0]
	own.SourceImportPath, own.besideHeld = group.SourceImportPath, true
	own.handBack = handBackTarget{}
	if len(own.SegmentFiles) > 1 {
		own.discWork = group.discWork
	}
	return own
}

// skipOf is se with the files of the scanned book it is about, which
// handleOwnershipSkip notes as left alone.
func skipOf(se *ownershipSkip, book *Book) *ownershipSkip {
	if se != nil {
		se.scanned, _ = scannedFilesOf(book) // without them nothing is noted
	}
	return se
}

// rearmOwnerForRescan flags a book whose rows just grew so the next scan
// re-reads it instead of trusting a scan-cache stamp written before the new
// files existed.
func rearmOwnerForRescan(bookID string, scanLog logger.Logger) {
	store := getStore()
	if store == nil {
		return
	}
	if err := store.MarkNeedsRescan(bookID); err != nil {
		scanLog.Warn("scan: could not flag book %s for rescan after appending files: %v", bookID, err)
	}
}

type ownershipSkipsKey struct{}

// withOwnershipSkips attaches c to ctx so every ProcessBooksParallel call of a
// run records into one collector.
func withOwnershipSkips(ctx context.Context, c *OwnershipSkips) context.Context {
	return context.WithValue(ctx, ownershipSkipsKey{}, c)
}

// ownershipSkipsFrom returns the collector attached to ctx, or nil.
func ownershipSkipsFrom(ctx context.Context) *OwnershipSkips {
	c, _ := ctx.Value(ownershipSkipsKey{}).(*OwnershipSkips)
	return c
}

// resynthesizeChaptersAfterAppend rebuilds a grown book's chapters from ALL of
// its rows. PersistChaptersForBook is idempotent -- it returns as soon as a
// book has any chapters -- so without this a book first imported with 20 of
// its 40 files kept 20 files' worth of chapters after the other 20 were
// appended: the truncation moved from the rows into the chapter list.
//
// It only replaces a list that was itself synthesized from the files: one
// chapter per pre-append file, in order, each titled with that file's title or
// name (chaptersAreOnePerFile). A list from a metadata provider or edited by
// the user has other titles or another count, and is kept as it is -- the new
// files are then simply not in it, which is recoverable; overwriting someone's
// chapter list is not. If synthesis yields nothing the stale synthesized list
// is cleared rather than kept, so the next scan's PersistChaptersForBook
// derives it afresh.
func resynthesizeChaptersAfterAppend(ctx context.Context, bookID string, appended []string, scanLog logger.Logger) {
	store := getStore()
	if store == nil {
		return
	}
	ps := resolveChapterStore(store)
	if ps == nil {
		return
	}
	files, err := store.GetBookFiles(bookID)
	if err != nil {
		scanLog.Warn("scan: could not re-read book %s to rebuild its chapters after appending files: %v", bookID, err)
		return
	}
	if len(files) <= 1 {
		return
	}
	existing, err := ps.GetChaptersForBook(bookID)
	if err != nil {
		scanLog.Warn("scan: could not read the chapters of book %s after appending files; leaving them as they are: %v", bookID, err)
		return
	}
	if len(existing) > 0 {
		isNew := make(map[string]bool, len(appended))
		for _, f := range appended {
			isNew[f] = true
		}
		before := make([]database.BookFile, 0, len(files))
		for _, f := range files {
			if !isNew[f.FilePath] {
				before = append(before, f)
			}
		}
		if !chaptersAreOnePerFile(existing, before) {
			scanLog.Info("scan: kept the chapters of book %s after appending files: they were not synthesized from its files (provider- or user-supplied), so the new files are not in them", bookID)
			return
		}
	}
	chapters := synthesizeMultiFileChapters(ctx, files, scanLog)
	dbChapters := make([]database.Chapter, len(chapters))
	for i, c := range chapters {
		dbChapters[i] = database.Chapter{ID: c.ID, StartSec: c.StartSec, EndSec: c.EndSec, Title: c.Title, Source: chaptersource.Synthesized}
	}
	if err := ps.SaveChaptersForBook(bookID, dbChapters); err != nil {
		scanLog.Warn("scan: could not rebuild chapters of book %s after appending files: %v", bookID, err)
	}
}

// chaptersAreOnePerFile reports whether chapters is the list
// synthesizeMultiFileChapters builds from files: one chapter per file, in the
// rows' order, titled with the row's title or the file's name (with or without
// its extension).
func chaptersAreOnePerFile(chapters []database.Chapter, files []database.BookFile) bool {
	if len(chapters) != len(files) {
		return false
	}
	for i, f := range files {
		base := filepath.Base(f.FilePath)
		t := chapters[i].Title
		if t != base && t != strings.TrimSuffix(base, filepath.Ext(base)) && (f.Title == "" || t != f.Title) {
			return false
		}
	}
	return true
}
