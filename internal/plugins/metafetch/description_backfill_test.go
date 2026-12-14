// file: internal/plugins/metafetch/description_backfill_test.go
// guid: 0723a02a-3f09-4773-ad64-1030260dda57

package metafetch

import (
	"context"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

const (
	descTeaser = "A boy finds a ring & must destroy it."
	descFull   = "A boy finds a ring & must destroy it.\n\nThe full publisher summary goes on for paragraphs."
)

func descSerialItems(ctx context.Context, _ tasks.Parallelism, n int, _ kindItemsOptions, fn func(context.Context, int) error) error {
	for i := range n {
		if err := fn(ctx, i); err != nil {
			return err
		}
	}
	return nil
}

func descStrPtr(s string) *string { return &s }

func runDescBackfill(t *testing.T, s *database.PebbleStore, fa *fakeAudible, live bool, params descBackfillParams) descBackfillResult {
	t.Helper()
	env := descBackfillEnv{
		kindEnv: kindEnv{
			Live:       live,
			Progress:   func(int, int, string) {},
			Items:      descSerialItems,
			Checkpoint: func(any) error { return nil },
		},
		Store:     s,
		NewClient: func() audibleIdentitySearcher { return fa },
	}
	if live {
		env.Writer = s
	}
	res, err := descBackfillCore(context.Background(), params, env)
	require.NoError(t, err)
	return res
}

func descFixture(t *testing.T) (*database.PebbleStore, *fakeAudible, map[string]string) {
	t.Helper()
	fa := &fakeAudible{byASIN: map[string]*metadata.AudibleIdentity{}}
	_, s := newASINTestPlugin(t, fa)
	for _, a := range []string{"B001", "B002", "B003", "B004"} {
		fa.byASIN[a] = &metadata.AudibleIdentity{ASIN: a, Title: "Book " + a, Description: descFull, Teaser: descTeaser}
	}
	// Audible answers B005 with a replacement product.
	fa.byASIN["B005"] = &metadata.AudibleIdentity{ASIN: "B999", Title: "Other", Description: descFull, Teaser: descTeaser}
	ids := map[string]string{}
	for name, b := range map[string]*database.Book{
		// The teaser exactly as the new plain-text form stores it.
		"teaser": {Title: "Teaser", ASIN: descStrPtr("B001"), Description: descStrPtr(descTeaser)},
		// The old provider's form: tags deleted inline, entity kept.
		"legacy": {Title: "Legacy", ASIN: descStrPtr("B002"), Description: descStrPtr("A boy finds a ring &amp; must destroy it.")},
		"edited": {Title: "Edited", ASIN: descStrPtr("B003"), Description: descStrPtr("My own notes about this book.")},
		"empty":  {Title: "Empty", ASIN: descStrPtr("B004")},
		"noasin": {Title: "No ASIN", Description: descStrPtr(descTeaser)},
		"moved":  {Title: "Moved", ASIN: descStrPtr("B005"), Description: descStrPtr(descTeaser)},
	} {
		ids[name] = mkBook(t, s, b).ID
	}
	return s, fa, ids
}

func descOf(t *testing.T, s *database.PebbleStore, id string) string {
	t.Helper()
	b, err := s.GetBookByID(id)
	require.NoError(t, err)
	if b.Description == nil {
		return ""
	}
	return *b.Description
}

func TestDescriptionBackfill_PreviewWritesNothing(t *testing.T) {
	s, fa, ids := descFixture(t)
	res := runDescBackfill(t, s, fa, false, descBackfillParams{})
	require.True(t, res.DryRun)
	require.EqualValues(t, 4, res.Rewritten, "teaser, legacy, edited and empty would be rewritten")
	require.EqualValues(t, 1, res.Filled)
	require.Len(t, res.Changes, 4)
	require.Equal(t, descTeaser, descOf(t, s, ids["teaser"]))
}

func TestDescriptionBackfill_LiveRewritesEveryBookWithAnASIN(t *testing.T) {
	s, fa, ids := descFixture(t)
	res := runDescBackfill(t, s, fa, true, descBackfillParams{})
	require.EqualValues(t, 4, res.Rewritten)
	require.EqualValues(t, 1, res.Filled, "the empty description")
	require.EqualValues(t, 1, res.SkippedNoASIN)
	require.EqualValues(t, 1, res.NotOnAudible, "Audible answered a different ASIN")
	require.EqualValues(t, 5, res.Lookups, "no request for the ASIN-less book")
	teasers := 0
	for _, c := range res.Changes {
		if c.WasTeaser {
			teasers++
		}
	}
	require.Equal(t, 2, teasers, "teaser and legacy were the old teaser")

	for _, k := range []string{"teaser", "legacy", "edited", "empty"} {
		require.Equal(t, descFull, descOf(t, s, ids[k]), k)
	}
	require.Equal(t, descTeaser, descOf(t, s, ids["moved"]))
	require.Equal(t, descTeaser, descOf(t, s, ids["noasin"]))

	hist, err := s.GetMetadataChangeHistory(ids["teaser"], "description", 10)
	require.NoError(t, err)
	require.NotEmpty(t, hist, "the rewrite records a history row")

	// A second run finds every book already current and writes nothing.
	again := runDescBackfill(t, s, fa, true, descBackfillParams{})
	require.EqualValues(t, 0, again.Rewritten)
	require.EqualValues(t, 4, again.AlreadyCurrent)
}

func TestDescriptionBackfill_BookIDsAndLimit(t *testing.T) {
	s, fa, ids := descFixture(t)
	res := runDescBackfill(t, s, fa, true, descBackfillParams{BookIDs: []string{ids["legacy"]}})
	require.EqualValues(t, 1, res.Scanned)
	require.EqualValues(t, 1, res.Rewritten)
	require.Equal(t, descTeaser, descOf(t, s, ids["teaser"]))

	s2, fa2, _ := descFixture(t)
	res = runDescBackfill(t, s2, fa2, false, descBackfillParams{Limit: 1})
	require.EqualValues(t, 1, res.Lookups)
}

func TestIsAudibleTeaser(t *testing.T) {
	require.True(t, isAudibleTeaser("HelloWorld &amp; more", "Hello\n\nWorld & more"))
	require.False(t, isAudibleTeaser("Hello World and more", "Hello World & more"))
	require.False(t, isAudibleTeaser("anything", ""))
}

func TestDescriptionBackfill_SkipsLockedAndRetired(t *testing.T) {
	s, fa, ids := descFixture(t)
	require.NoError(t, s.UpsertMetadataFieldState(&database.MetadataFieldState{
		BookID: ids["teaser"], Field: database.FieldKeyDescription, OverrideValue: new(`""`), OverrideLocked: true,
	}))
	require.NoError(t, s.DeleteBook(ids["legacy"]))
	res := runDescBackfill(t, s, fa, true, descBackfillParams{BookIDs: []string{ids["teaser"], ids["legacy"]}})
	require.EqualValues(t, 1, res.SkippedLocked)
	require.EqualValues(t, 0, res.Rewritten)
	require.Equal(t, descTeaser, descOf(t, s, ids["teaser"]))
}

// The ASIN backfill writes the matched product's full description with the
// ASIN, replacing the old teaser (owner, 2026-12-13).
func TestASINBackfill_WritesAudibleDescription(t *testing.T) {
	fa := rrFake()
	prod := rrProduct()
	prod.Description = descFull
	fa.byTitle["red rising"] = []metadata.AudibleIdentity{prod}
	fa.byKW[isbnRR] = []metadata.AudibleIdentity{prod}
	p, s := newASINTestPlugin(t, fa)
	aid := mkAuthor(t, s, "Pierce Brown")
	b := mkBook(t, s, &database.Book{Title: "Red Rising", AuthorID: &aid, ISBN13: new(isbnRR), FilePath: "/x/rr.m4b",
		Description: descStrPtr(descTeaser)})
	runASIN(t, p, `{"dry_run":false}`)
	require.Equal(t, descFull, descOf(t, s, b.ID))
}
