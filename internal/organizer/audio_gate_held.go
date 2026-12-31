// file: internal/organizer/audio_gate_held.go
// guid: 7af57efa-210d-4958-bceb-6cbdaa0a428f

package organizer

import (
	"context"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// judge is heldReason, with the verdict kept for the Review page
// (database.HeldImport): written for a held book, removed for one that passes.
// Only for a book that waits to be brought in: any other has its library copy.
// A failed write only leaves the page behind.
func (g *audioGate) judge(book *database.Book, log logger.Logger) string {
	reason := g.heldReason(book, log)
	s, ok := g.svc.db.(database.HeldImportStore)
	if !ok || !AwaitsFirstPlacement(book) {
		return reason
	}
	h := database.HeldImport{BookID: book.ID, LastTried: time.Now().UTC(),
		Notes: []database.HeldNote{{Kind: database.HeldAudioCheck, Reason: reason, Books: []string{book.ID}}}}
	var err error
	if reason != "" {
		err = s.PutHeldImport(context.Background(), h)
	} else if g.wasHeld(s, h.ID(), log) && !g.held[h.ID()].NeedsMetadata() {
		// One that waited for its details keeps its record until it is placed:
		// it is what lets a later scan try again (confirmed_gate.go).
		err = s.DeleteHeldImport(context.Background(), h.ID())
	}
	if err != nil {
		log.Warn("Organize: the review list of held books is not up to date for %s: %v", book.ID, err)
	}
	return reason
}

// wasHeld reports whether the run began with a record of the id.
func (g *audioGate) wasHeld(s database.HeldImportStore, id string, log logger.Logger) bool {
	g.heldOnce.Do(func() {
		var err error
		if g.held, err = s.ListHeldImports(context.Background()); err != nil {
			log.Warn("Organize: the review list of held books cannot be read: %v", err)
		}
	})
	_, ok := g.held[id]
	return ok
}

// dropPlaced removes the records of books organize no longer looks at: placed in
// the library, trashed, merged or deleted since.
func (g *audioGate) dropPlaced(log logger.Logger) {
	s, ok := g.svc.db.(database.HeldImportStore)
	if !ok {
		return
	}
	g.wasHeld(s, "", log)
	for id, h := range g.held {
		if h.BookID == "" {
			continue
		}
		b, err := g.svc.db.GetBookByID(h.BookID)
		if err != nil || b != nil && AwaitsFirstPlacement(b) {
			continue
		}
		if err := s.DeleteHeldImport(context.Background(), id); err != nil {
			log.Warn("Organize: the review record of %s could not be removed: %v", h.BookID, err)
		}
	}
}
