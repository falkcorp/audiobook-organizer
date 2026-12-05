// file: internal/playlist/evaluator_added_at_test.go
// version: 1.0.0
// guid: 7b0d3e58-9c21-4a6f-8e14-2f5a6c90d713
// last-edited: 2026-12-02

package playlist

import (
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// A smart playlist sorted by date_added orders an organize copy by its date
// added (inherited from its source), not by when its row was created.
func TestCompareBookField_DateAddedUsesEffectiveAddedAt(t *testing.T) {
	added2023 := time.Date(2023, 5, 1, 0, 0, 0, 0, time.UTC)
	created2024 := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
	organized2026 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	copyOfOld := &database.Book{Title: "Batman: The Long Halloween", CreatedAt: &organized2026, AddedAt: &added2023}
	plain := &database.Book{Title: "Batman: Year One", CreatedAt: &created2024}
	for _, field := range []string{"date_added", "added"} {
		if got := compareBookField(copyOfOld, plain, field); got != -1 {
			t.Errorf("%s: compare(copy added 2023, book added 2024) = %d, want -1", field, got)
		}
		if got := compareBookField(plain, copyOfOld, field); got != 1 {
			t.Errorf("%s: compare(book added 2024, copy added 2023) = %d, want 1", field, got)
		}
	}
}
