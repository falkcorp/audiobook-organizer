// file: internal/scanner/scan_outcome.go
// guid: 3f7a5d33-e075-410e-b3c8-d6605a55476c

package scanner

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// How much of an outcome is named one by one. The counts are of everything.
const (
	outcomeBooks   = 500
	outcomeFolders = 100
)

// CreatedBook is a book a run brought into the library.
type CreatedBook struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Path  string `json:"path"`
}

// ScanOutcome is what a run over a folder a person named came to.
type ScanOutcome struct {
	// Found counts the books read off the folder. Created are new in the library
	// and Known were in it already.
	Found, Created, Known int
	// Books are created ones by path, and Held the folders with files that were
	// left out, with the reasons; both are cut (outcomeBooks, outcomeFolders).
	Books []CreatedBook
	Held  []database.HeldImport
	// HeldFiles counts the files left out in all folders.
	HeldFiles int
}

// outcomeRun collects a run's books. One book is saved more than once when the
// AI names it, so books are kept, not counted.
type outcomeRun struct {
	unchanged atomic.Int64
	mu        sync.Mutex
	created   map[string]string // path by book id
	known     map[string]struct{}
}

type outcomeRunKey struct{}

func withOutcomeRun(ctx context.Context) (context.Context, *outcomeRun) {
	r := &outcomeRun{created: map[string]string{}, known: map[string]struct{}{}}
	return context.WithValue(ctx, outcomeRunKey{}, r), r
}

func outcomeRunFrom(ctx context.Context) *outcomeRun {
	r, _ := ctx.Value(outcomeRunKey{}).(*outcomeRun)
	return r
}

// saved notes a book after its save. It does nothing on a nil run.
func (r *outcomeRun) saved(b *Book) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if b.createdRowID != "" {
		r.created[b.createdRowID] = b.FilePath
	} else {
		r.known[b.FilePath] = struct{}{}
	}
}

// skippedUnchanged notes a book that did not need to be read.
func (r *outcomeRun) skippedUnchanged() {
	if r != nil {
		r.unchanged.Add(1)
	}
}

// outcome sums the run up and lists what it held back for review, as a scan of
// the library does.
func (r *outcomeRun) outcome(ctx context.Context, found int, held *heldRun, db scanServiceStore, log logger.Logger) ScanOutcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	o := ScanOutcome{Found: found, Created: len(r.created), Known: len(r.known) + int(r.unchanged.Load())}
	for id, path := range r.created {
		o.Books = append(o.Books, CreatedBook{ID: id, Title: filepath.Base(path), Path: path})
	}
	slices.SortFunc(o.Books, func(a, b CreatedBook) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(a.ID, b.ID))
	})
	o.Books = o.Books[:min(len(o.Books), outcomeBooks)]
	for i := range o.Books {
		// The title as it stands now: the AI and an organize come after the save.
		if b, err := getStore().GetBookByID(o.Books[i].ID); err == nil && b != nil {
			o.Books[i].Title, o.Books[i].Path = b.Title, b.FilePath
		}
	}
	for _, h := range held.records() {
		for _, n := range h.Notes {
			o.HeldFiles += n.FileCount
		}
		if len(o.Held) < outcomeFolders {
			o.Held = append(o.Held, h)
		}
		if err := held.store(ctx, db, h.Folder, false); err != nil {
			log.Warn("What the import held back in %s is not listed for review: %v", h.Folder, err)
		}
	}
	return o
}
