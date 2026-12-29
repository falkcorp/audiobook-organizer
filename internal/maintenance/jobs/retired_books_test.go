// file: internal/maintenance/jobs/retired_books_test.go
// guid: 773921d4-5760-4808-bfa3-023bd64ec298

package jobs

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
)

// A job lists its books at the start and can write one hours later. A book
// trashed or merged into another in between is left exactly as it is.
func TestJobs_LeaveABookRetiredAfterTheListingAlone(t *testing.T) {
	authorID, king, audible, asin := 7, "Stephen King", "audible", "B000TEST00"
	jobs := map[string]struct {
		job  maintenance.MaintenanceJob
		book database.Book
	}{
		"normalize-primary-flags":  {&normalizePrimaryFlagsJob{}, database.Book{ID: "b", Title: "Solo"}},
		"fix-author-narrator-swap": {&fixAuthorNarratorSwapJob{}, database.Book{ID: "b", Title: "Swapped", AuthorID: &authorID, Narrator: &king}},
		"fix-read-by-narrator": {&fixReadByNarratorJob{}, database.Book{ID: "b", Title: "read by Jane Doe", AuthorID: &authorID,
			FilePath: "/audiobooks/Stephen King/My Book/chapter.mp3"}},
		"backfill-metadata-source-hash": {&backfillMetadataSourceHashJob{}, database.Book{ID: "b", Title: "Hashed", MetadataSource: &audible, ASIN: &asin}},
	}
	yes, into := true, "survivor"
	retire := map[string]func(*database.Book){
		"live":    nil,
		"trashed": func(b *database.Book) { b.MarkedForDeletion = &yes },
		"merged":  func(b *database.Book) { b.MergedIntoBookID = &into },
	}
	for name, tc := range jobs {
		for how, put := range retire {
			t.Run(name+"/"+how, func(t *testing.T) {
				store, rows := newLostUpdateStore(tc.book)
				store.GetAuthorByIDFunc = func(id int) (*database.Author, error) {
					return &database.Author{ID: id, Name: king}, nil
				}
				modify := store.ModifyBookFunc
				var before database.Book
				store.ModifyBookFunc = func(id string, fn func(*database.Book) error) (*database.Book, error) {
					rows.mu.Lock()
					rows.landDuration(id)
					if put != nil {
						put(rows.rows[id])
					}
					before = *rows.rows[id]
					rows.mu.Unlock()
					return modify(id, fn)
				}
				require.NoError(t, tc.job.Run(context.Background(), store, &nopReporter{}, false))
				require.Equal(t, "b", before.ID, "the job never reached its write; the case tests nothing")
				if put == nil {
					require.NotEqual(t, before, *rows.get("b"), "the job did not write the live book")
					return
				}
				require.Equal(t, before, *rows.get("b"))
			})
		}
	}
}
