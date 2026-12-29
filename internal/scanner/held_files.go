// file: internal/scanner/held_files.go
// guid: 7697863d-fd07-4234-a1a0-3cd0a9ca60d7

package scanner

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// What a scan leaves for later is kept per folder (database.HeldImport), so the
// Review page can say which files are not in the library and why. A folder's
// record is replaced each time a batch reads the folder and removed once the walk
// finds nothing unread in it. Nothing decides by these records.
//
// Only what a person may want to act on or wait for is kept. Plain copies of
// listed books, files of trashed books as they were recorded, and content on the
// block list are left out: there are over a hundred thousand of them.

// heldFilesListed bounds how many files one note names; it counts all.
const heldFilesListed = 20

// heldRun collects a run's held files by folder. The zero value is ready.
type heldRun struct {
	mu      sync.Mutex
	folders map[string][]database.HeldNote
}

// add notes files, each under its own folder. Files held for one reason in one
// folder share a note.
func (r *heldRun) add(n database.HeldNote, files ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.folders == nil {
		r.folders = map[string][]database.HeldNote{}
	}
	for _, f := range files {
		folder := filepath.Dir(f)
		notes := r.folders[folder]
		at := slices.IndexFunc(notes, func(o database.HeldNote) bool {
			return o.Kind == n.Kind && o.Reason == n.Reason && slices.Equal(o.Books, n.Books)
		})
		if at < 0 {
			at = len(notes)
			notes = append(notes, database.HeldNote{Kind: n.Kind, Reason: n.Reason, Books: n.Books})
		}
		notes[at].FileCount++
		if len(notes[at].Files) < heldFilesListed {
			notes[at].Files = append(notes[at].Files, filepath.Base(f))
		}
		r.folders[folder] = notes
	}
}

// addFolder notes a whole folder that was not looked into.
func (r *heldRun) addFolder(n database.HeldNote, folder string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.folders == nil {
		r.folders = map[string][]database.HeldNote{}
	}
	r.folders[filepath.Clean(folder)] = []database.HeldNote{n}
}

// records are the run's held files so far, by folder.
func (r *heldRun) records() []database.HeldImport {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]database.HeldImport, 0, len(r.folders))
	for _, folder := range slices.Sorted(maps.Keys(r.folders)) {
		out = append(out, database.HeldImport{Folder: folder, Notes: slices.Clone(r.folders[folder])})
	}
	return out
}

// store writes what the run held back in folder. A folder that was read to the
// end (done) with nothing held loses its record.
func (r *heldRun) store(ctx context.Context, db scanServiceStore, folder string, done bool) error {
	s, ok := db.(database.HeldImportStore)
	if !ok {
		return nil
	}
	folder = filepath.Clean(folder)
	r.mu.Lock()
	notes := r.folders[folder]
	delete(r.folders, folder)
	r.mu.Unlock()
	h := database.HeldImport{Folder: folder, Notes: notes, LastTried: time.Now().UTC()}
	switch {
	case len(notes) > 0:
		return s.PutHeldImport(ctx, h)
	case done:
		return s.DeleteHeldImport(ctx, h.ID())
	}
	return nil
}

// noteHeldSkip keeps the files of a skipped save that a person may want to see.
func noteHeldSkip(ctx context.Context, s *ownershipSkip) {
	d := scanDeferralsFrom(ctx)
	if d == nil {
		return
	}
	switch {
	case len(s.held) > 0:
		for _, h := range s.held {
			if h.unsure {
				d.held.add(database.HeldNote{Kind: database.HeldMaybeNew, Reason: h.why, Books: []string{s.AppendTo}}, h.path)
			}
		}
	case s.hold == holdCopy || s.copyKept || s.blocked || s.plainTrash():
	case s.hold != holdNone:
		d.held.add(database.HeldNote{Kind: database.HeldMaybeNew, Reason: s.Reason, Books: s.Owners}, s.heldFiles...)
	case len(s.newFiles)+len(s.changedFiles) > 0:
		d.held.add(database.HeldNote{Kind: database.HeldMaybeNew, Reason: s.Reason, Books: s.Owners}, slices.Concat(s.newFiles, s.changedFiles)...)
	default:
		files := s.scanned
		if len(files) == 0 {
			files = []string{s.Path}
		}
		d.held.add(database.HeldNote{Kind: database.HeldUnclear, Reason: s.Reason, Books: s.Owners}, files...)
	}
}

// heldFolders are the records as a walk meets them. A nil one does nothing.
type heldFolders struct {
	store   database.HeldImportStore
	records map[string]database.HeldImport // by folder
	// downloading are the folders this walk passed over. The walk skips from one
	// goroutine per subtree.
	mu          sync.Mutex
	downloading map[string]bool
}

func loadHeldFolders(ctx context.Context, db scanServiceStore, log logger.Logger) *heldFolders {
	s, ok := db.(database.HeldImportStore)
	if !ok {
		return nil
	}
	all, err := s.ListHeldImports(ctx)
	if err != nil {
		log.Warn("The list of held files cannot be read, so it is not tidied: %v", err)
		return nil
	}
	h := &heldFolders{store: s, records: map[string]database.HeldImport{}, downloading: map[string]bool{}}
	for _, r := range all {
		if r.Folder != "" {
			h.records[r.Folder] = r
		}
	}
	return h
}

// skipped returns skip, and keeps the folder when it is set.
func (h *heldFolders) skipped(folder string, skip bool) bool {
	if h != nil && skip {
		h.mu.Lock()
		h.downloading[filepath.Clean(folder)] = true
		h.mu.Unlock()
	}
	return skip
}

// dropSettled removes the records of folders under root in which the walk found
// no unread file: they were imported, removed or taken out of the scan.
func (h *heldFolders) dropSettled(ctx context.Context, root string, direct bool, unread map[string][]database.ScanPendingFile, log logger.Logger) {
	if h == nil {
		return
	}
	for folder, r := range h.records {
		if len(unread[folder]) > 0 || direct && folder != root || !pathutil.IsWithin(folder, root) || h.passedOver(folder) {
			continue
		}
		if err := h.store.DeleteHeldImport(ctx, r.ID()); err != nil {
			log.Warn("The record of held files in %s could not be removed: %v", folder, err)
		}
	}
}

// passedOver reports that the walk skipped folder or one above it.
func (h *heldFolders) passedOver(folder string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for {
		if h.downloading[folder] {
			return true
		}
		up := filepath.Dir(folder)
		if up == folder {
			return false
		}
		folder = up
	}
}

// storeDownloading writes a record for each folder the walk passed over because
// its torrent is not finished. No batch ever reads such a folder.
func (h *heldFolders) storeDownloading(ctx context.Context, log logger.Logger) {
	if h == nil {
		return
	}
	now := time.Now().UTC()
	for folder := range h.downloading {
		r := database.HeldImport{Folder: folder, Notes: []database.HeldNote{{Kind: database.HeldDownloading}}, LastTried: now}
		if err := h.store.PutHeldImport(ctx, r); err != nil && ctx.Err() == nil {
			log.Warn("The unfinished download %s is not listed for review: %v", folder, err)
		}
	}
}
