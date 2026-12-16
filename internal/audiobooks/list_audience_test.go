// file: internal/audiobooks/list_audience_test.go
// guid: b5320a29-b9e1-4b94-9de6-ef8f04d2a621

package audiobooks

import (
	"context"
	"fmt"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

// TestGetAudiobooks_AudienceFilters pins the web list's audience rule: books
// the owner hid never reach anyone else, explicit books only reach callers who
// opted in, and the page, its total and the count agree, for a plain listing
// and for a search.
func TestGetAudiobooks_AudienceFilters(t *testing.T) {
	const total = 30
	ps, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = ps.Close() })
	ps.WaitForWarmup()

	primary := true
	yes := true
	hidden, explicit, hiddenOrExplicit := 0, 0, 0
	for i := range total {
		b := &database.Book{Title: fmt.Sprintf("Book %04d", i), IsPrimaryVersion: &primary}
		if i%3 == 0 {
			b.HiddenFromOthers = true
			hidden++
		}
		if i%5 == 0 {
			b.Explicit = &yes
			explicit++
		}
		if i%3 == 0 || i%5 == 0 {
			hiddenOrExplicit++
		}
		_, err := ps.CreateBook(b)
		require.NoError(t, err)
	}
	svc := NewAudiobookService(ps)
	ctx := context.Background()

	want := map[audience.Audience]int{
		audience.Everything: total,
		audience.Explicit:   total - hidden,
		audience.Clean:      total - hiddenOrExplicit,
	}
	for _, aud := range audience.All {
		t.Run(aud.String(), func(t *testing.T) {
			f := ListFilters{
				IsPrimaryVersion:        &primary,
				SortBy:                  "title",
				SortOrder:               "asc",
				ExcludeHiddenFromOthers: aud.ExcludesHidden(),
				ExcludeExplicit:         aud.ExcludesExplicit(),
			}
			for _, search := range []string{"", "Book"} {
				books, n, err := svc.GetAudiobooksWithTotal(ctx, 100, 0, search, nil, nil, f)
				require.NoError(t, err)
				require.Len(t, books, want[aud], "search %q", search)
				if n >= 0 {
					require.Equal(t, want[aud], n, "search %q: total", search)
				}
				for _, b := range books {
					require.True(t, aud.Allows(&b), "search %q: %s leaked to %s", search, b.Title, aud)
				}
			}
			// A short page still fills from visible books only.
			page, err := svc.GetAudiobooks(ctx, 5, 0, "", nil, nil, f)
			require.NoError(t, err)
			require.Len(t, page, 5)

			count, err := svc.CountAudiobooksFiltered(ctx, f)
			require.NoError(t, err)
			require.Equal(t, want[aud], count)
		})
	}
}
