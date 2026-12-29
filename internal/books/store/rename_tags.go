// file: internal/books/store/rename_tags.go
// guid: 9a95e243-75da-45a2-8e39-4f8909a5bd01

package store

import (
	"context"
	"runtime"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// markRenamedForTags marks the books that name a renamed author or series, whose
// files hold the old name, for write-back. It lives beside the rename so every
// rename, an undo's included, marks: a caller cannot forget it.
//
// It runs after the rename committed and its name lock was released. A failure is
// logged, not returned: the rename stands, and only that book's files keep the
// old name. Retired books (trashed, or merged into another) are left alone; the
// write-back skips them.
func (p *PebbleStore) markRenamedForTags(what string, id int, list func(int) ([]BookCore, error)) {
	books, err := list(id)
	if err != nil {
		logger.ErrorCtx(context.Background(), "rename: its books could not be listed, so their files keep the old name", "renamed", what, "id", id, "error", logger.SanitizeLogErr(err))
		return
	}
	seen := make(map[string]bool, len(books))
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.NumCPU())
	for i := range books {
		b := &books[i]
		// A book can be listed once per role; each is written by one worker.
		if seen[b.ID] || b.IsRetired() {
			continue
		}
		seen[b.ID] = true
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if _, _, err := ModifyLiveBook(p, b.ID, func(row *Book) error {
				before := *row
				MarkTagChanges(&before, row, true)
				return nil
			}); err != nil {
				logger.ErrorCtx(context.Background(), "rename: a book could not be marked for write-back, so its files keep the old name",
					"renamed", what, "id", id, "book", b.ID, "error", logger.SanitizeLogErr(err))
			}
		})
	}
	wg.Wait()
}
