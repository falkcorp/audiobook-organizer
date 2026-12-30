// file: internal/scanner/owner_whole.go
// guid: 1c81e2c9-64a4-4a5a-ba70-9d7717971f53

package scanner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// fileClaims are the books with a row on one scanned file. A row whose book no
// longer exists claims nothing.
type fileClaims struct {
	live, trashed, retired []string
}

func (c fileClaims) none() bool { return len(c.live)+len(c.trashed)+len(c.retired) == 0 }

func (c fileClaims) all() []string { return slices.Concat(c.live, c.trashed, c.retired) }

// readRefusedAsOwners replaces every book the save would refuse for its files'
// ownership by the books that own those files, each read with ALL its files.
//
// The walk reads one folder at a time, and a book can hold more than the folder's
// group: chapters in two folders, two formats side by side (each its own group),
// a record whose file is gone but not flagged so, or files another book has
// records of too. The save refuses such a group, and then nothing ran for the
// owner: its rescan flag never cleared, its files never got a scan stamp, and
// every scan queued the folder again. On 2026-12-28 at least 1,637 groups in 1,296
// folders were in that state (issue 5920).
//
// An owner is read from its own records at the path it is stored at, so nothing
// of it moves. No record is created, moved or removed. An owner that cannot be
// read that way (ownerWhole) is left to the save, whose refusal puts the group on
// the review list. So are, file by file, the files beside an owner that are not
// its own: this scan does not guess whether they belong to it.
//
// The gate is deferGroupsToOwnership's: a book the worker skips as unchanged is
// not judged.
func readRefusedAsOwners(ctx context.Context, books []Book) []Book {
	store := getStore()
	if store == nil {
		return books
	}
	cache := scanCacheFor(ctx)
	freshCutoff, _ := rescanGateNow(time.Now())
	unchanged := func(files []string) bool {
		skip, _ := classifySkipBook(files, cache, freshCutoff, os.Stat)
		return skip
	}
	out := make([]Book, 0, len(books))
	for i := range books {
		b := &books[i]
		if ctx.Err() != nil || b.handBack.whole || unchanged(scanFileSetFor(b)) {
			out = append(out, *b)
			continue
		}
		v, err := checkFileOwnership(b)
		if err != nil || !v.skip || v.appendTo != "" {
			out = append(out, *b)
			continue
		}
		owners := map[string]bool{}
		for _, c := range v.byFile {
			for _, id := range c.live {
				owners[id] = true
			}
		}
		read := map[string]bool{}
		var parts []Book
		for _, id := range slices.Sorted(maps.Keys(owners)) {
			whole, err := ownerWhole(ctx, store, id, b)
			if err != nil {
				logger.WarnCtx(ctx, "scanner: a book cannot be read from its own records; its folder is left for review",
					"book_id", id, "path", b.FilePath, "error", err)
				continue
			}
			files := whole.wholeFiles()
			for _, f := range files {
				read[f] = true
			}
			if !unchanged(files) {
				parts = append(parts, whole)
			}
		}
		if len(read) == 0 {
			out = append(out, *b)
			continue
		}
		for f, c := range v.byFile {
			if !c.none() || read[f] {
				continue
			}
			at, err := rowlessLiveBookAt(store, f)
			if err == nil && at != nil {
				parts = append(parts, Book{FilePath: f, Format: strings.ToLower(filepath.Ext(f)),
					handBack: handBackTarget{bookID: at.ID, rowless: true}})
				read[f] = true
			}
		}
		noteBesideOwners(ctx, v.byFile, read, slices.Sorted(maps.Keys(owners)))
		logger.DebugCtx(ctx, "scanner: the books owning a group's files are read instead of the group",
			"path", b.FilePath, "reason", v.reason, "books", len(parts), "owners", len(owners))
		out = append(out, parts...)
	}
	return out
}

// noteBesideOwners notes the scanned files no book is read for: they are left
// alone, and those a person may want to see go on the review list. Files only a
// trashed book or a retired version has a record of are known, and are not listed.
func noteBesideOwners(ctx context.Context, byFile map[string]fileClaims, read map[string]bool, owners []string) {
	d := scanDeferralsFrom(ctx)
	for _, f := range slices.SortedFunc(maps.Keys(byFile), util.CompareNatural) {
		if read[f] {
			continue
		}
		c := byFile[f]
		noteLeftAlone(ctx, []string{f}, slices.Concat(owners, c.all()))
		switch {
		case d == nil:
		case c.none():
			d.held.add(database.HeldNote{Kind: database.HeldMaybeNew, Books: owners,
				Reason: "new file beside a book's files; it was not added to the book"}, f)
		case len(c.live) > 0:
			d.held.add(database.HeldNote{Kind: database.HeldUnclear, Books: c.live,
				Reason: "several books have a record of this file"}, f)
		}
	}
}

// wholeFiles are the files of a book ownerWhole returned.
func (b *Book) wholeFiles() []string {
	switch {
	case len(b.directoryFiles) > 0:
		return b.directoryFiles
	case len(b.SegmentFiles) > 0:
		return b.SegmentFiles
	}
	return []string{b.FilePath}
}

// ownerWhole is the live book id as its own records describe it, for a scan that
// met group, some of its files. It is at the path it is stored at: its folder, or
// one of its files. An error says why it cannot be read: its path is neither, the
// store has another book at that path, or a file outside group is not to be read
// now (a download in progress, a disk that does not answer).
//
// A record whose file is gone is left out of the read and otherwise untouched.
func ownerWhole(ctx context.Context, store scannerStore, id string, group *Book) (Book, error) {
	b, err := store.GetBookByID(id)
	if err != nil {
		return Book{}, err
	}
	if b == nil || isPutAway(b) {
		return Book{}, errors.New("it left the library")
	}
	at, err := store.GetBookByFilePath(b.FilePath)
	if err != nil {
		return Book{}, err
	}
	if at == nil || at.ID != id {
		return Book{}, errors.New("another book is stored at its path")
	}
	shell, err := isRetiredShell(store, id)
	if err != nil {
		return Book{}, err
	}
	if shell {
		return Book{}, errors.New("its files are retired versions of another book")
	}
	rows, err := store.GetBookFiles(id)
	if err != nil {
		return Book{}, err
	}
	met, err := scannedFilesOf(group)
	if err != nil {
		return Book{}, err
	}
	deferrals := scanDeferralsFrom(ctx)
	unfinished := deferrals.unfinished()
	inGroup, seen := pathSet(met), map[string]bool{}
	files := make([]string, 0, len(rows))
	for _, r := range rows {
		if seen[r.FilePath] {
			continue
		}
		seen[r.FilePath] = true
		if !inGroup[r.FilePath] {
			info, err := os.Stat(r.FilePath)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return Book{}, err
			}
			if unfinished.covers(r.FilePath) || deferrals.holdRecent(fs.FileInfoToDirEntry(info)) {
				return Book{}, fmt.Errorf("%s may still be downloading", r.FilePath)
			}
		}
		files = append(files, r.FilePath)
	}
	if len(files) == 0 {
		return Book{}, errors.New("none of its files is on disk")
	}
	slices.SortFunc(files, util.CompareNatural)

	whole := Book{FilePath: b.FilePath, SourceImportPath: group.SourceImportPath, besideHeld: true,
		handBack: handBackTarget{bookID: id, whole: true}}
	if slices.Contains(files, b.FilePath) {
		whole.Format = strings.ToLower(filepath.Ext(b.FilePath))
		if len(files) > 1 {
			whole.SegmentFiles = files
			whole.sharesDirectory, whole.discWork = group.sharesDirectory, group.discWork
			whole.timeRange, whole.timeRangeName = group.timeRange, group.timeRangeName
		}
		return whole, nil
	}
	if info, err := os.Stat(b.FilePath); err != nil || !info.IsDir() {
		return Book{}, errors.New("its path is neither its folder nor one of its files")
	}
	whole.directoryFiles = files
	if b.Format != "" {
		whole.Format = "." + strings.TrimPrefix(b.Format, ".")
	}
	return whole, nil
}

// ownRecordsVerdict is checkFileOwnership for a book ownerWhole returned: it is
// saved onto its owner as long as every file still is a record of that book. Who
// else has records of the files does not matter, since only the owner is written.
func ownRecordsVerdict(store scannerStore, book *Book) (fileOwnershipVerdict, error) {
	id := book.handBack.bookID
	refuse := func(why string) (fileOwnershipVerdict, error) {
		return fileOwnershipVerdict{skip: true, owners: []string{id}, reason: why}, nil
	}
	b, err := store.GetBookByID(id)
	if err != nil {
		return fileOwnershipVerdict{}, fmt.Errorf("owner lookup %s: %w", id, err)
	}
	if b == nil || isPutAway(b) {
		return refuse("the book owning these files left the library during the scan")
	}
	rows, err := store.GetBookFiles(id)
	if err != nil {
		return fileOwnershipVerdict{}, fmt.Errorf("book_files of owner %s: %w", id, err)
	}
	recorded := make(map[string]bool, len(rows))
	for _, r := range rows {
		recorded[r.FilePath] = true
	}
	for _, f := range book.wholeFiles() {
		if !recorded[f] {
			return refuse("the book owning these files changed during the scan")
		}
	}
	return fileOwnershipVerdict{sameBook: id}, nil
}

// onePerOwner drops the repeats of a book two folders of the walk were answered
// with.
func onePerOwner(books []Book) []Book {
	seen := map[string]bool{}
	return slices.DeleteFunc(books, func(b Book) bool {
		if !b.handBack.whole {
			return false
		}
		repeat := seen[b.handBack.bookID]
		seen[b.handBack.bookID] = true
		return repeat
	})
}

func pathSet(paths []string) map[string]bool {
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		set[p] = true
	}
	return set
}
