// file: internal/plugins/maintenance/author_asin_backfill_test.go
// guid: d201c6d9-33c0-4c50-aa11-e7fefafd6881

package maintenance

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	"github.com/falkcorp/audiobook-organizer/internal/catalog"
)

type staleASINList struct {
	authorASINReads
	rows []database.Author
}

func (s staleASINList) GetAllAuthors() ([]database.Author, error) { return s.rows, nil }

func TestAuthorASINBackfill(t *testing.T) {
	s, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	s.WaitForWarmup()
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	cat := database.NewCatalogStoreFromStore(s)
	state := func(name string, conflict bool, asins ...string) {
		require.NoError(t, cat.PutAuthorState(&database.CatalogAuthorState{Key: catalog.HarvestKey(name), Conflict: conflict, AuthorASINs: asins}))
	}
	author := func(name string, asin string) int {
		a, err := s.CreateAuthor(name)
		require.NoError(t, err)
		if asin != "" {
			state(name, false, asin)
		}
		return a.ID
	}
	one := author("Jane Smith", "B000000001")
	two := author("Mary Jones", "B000000002")
	for alias, asin := range map[string]string{"Jane Green": "B000000003", "Mary J Jones": "B000000002"} {
		_, err := s.CreateAuthorAlias(two, alias, "pen_name")
		require.NoError(t, err)
		state(alias, false, asin)
	}
	left := author("Bob Brown", "b000000004")
	right := author("Robert Brown", "B000000004")
	author("David Cross", "B000000005")
	holder := author("Dave Cross", "")
	_, err = s.AddAuthorASIN(holder, "B000000005")
	require.NoError(t, err)
	author("Chris Jones", "")
	state("Chris Jones", true, "B000000006")
	author("Alex Jones", "")
	state("Alex Jones", false, "B000000007", "B000000008")
	author("Unknown Author", "B000000009")
	author("example.com", "B000000010")
	gone := author("Alice Smith", "B000000001")
	rows, err := s.GetAllAuthors()
	require.NoError(t, err)
	_, err = s.MergeDeleteAuthor(gone, holder)
	require.NoError(t, err)
	run := func(w authorASINWriter, limit int, cursor authorASINCursor) authorASINResult {
		r, err := runAuthorASINBackfill(t.Context(), staleASINList{s, rows}, cat, s, w, authorASINParams{limit}, cursor, nil)
		require.NoError(t, err)
		return r
	}
	preview := run(nil, 0, authorASINCursor{})
	require.Equal(t, 2, preview.SkippedConflict)
	require.Equal(t, 2, preview.SkippedJunk)
	require.Equal(t, 1, preview.SkippedRetired)
	require.Equal(t, 3, preview.WouldAddTotal)
	require.Len(t, preview.WouldAdd, 3)
	require.Equal(t, one, preview.WouldAdd[0].ID)
	require.Equal(t, "Jane Green", preview.WouldAdd[2].Source)
	require.Equal(t, 2, preview.SharedTotal)
	require.ElementsMatch(t, []asinClaim{{left, "Bob Brown", "Bob Brown"}, {right, "Robert Brown", "Robert Brown"}}, preview.Shared[0].Authors)
	require.Contains(t, preview.Shared[1].Authors, asinClaim{ID: holder, Name: "Dave Cross"})
	for _, change := range preview.WouldAdd {
		a, err := s.FindAuthorByASIN(change.ASIN)
		require.NoError(t, err)
		require.Nil(t, a)
	}
	sample := run(nil, 1, authorASINCursor{})
	require.Len(t, sample.Shared, 1)
	require.Len(t, sample.WouldAdd, 1)
	require.Equal(t, 2, sample.SharedTotal)
	require.Equal(t, 3, sample.WouldAddTotal)
	resumed := run(nil, 0, authorASINCursor{AfterASIN: "B000000002", Result: authorASINResult{WouldAddTotal: 2, WouldAdd: preview.WouldAdd[:2:2]}})
	require.Equal(t, preview, resumed)
	def := authorASINBackfillNative(s, nil, nil)
	require.Equal(t, authorASINBackfillKind, def.Kind())
	common := tasks.CommonOf(def)
	require.Contains(t, common.Help, "no automatic undo")
	require.Contains(t, common.NotWhile, tasks.Kind("books.catalog.harvest-authors"))
	require.Contains(t, common.NotWhile, tasks.Kind("books.ai.author-scan-apply"))
	require.Error(t, json.Unmarshal([]byte(`{"dry_run":true}`), &authorASINParams{}))
	fence := writertest.New(def, tasks.ModeLive)
	w := gatedAuthorASINWriter{newBooksGate(fence, writer.SharedRows()), s}
	live := run(w, 0, authorASINCursor{})
	require.Equal(t, preview.WouldAdd, live.Written)
	require.Equal(t, preview.Shared, live.Shared)
	require.Equal(t, 3, live.Added)
	a, err := s.GetAuthorByID(two)
	require.NoError(t, err)
	require.Equal(t, []string{"B000000002", "B000000003"}, a.ASINs)
	a, err = s.FindAuthorByASIN("B000000004")
	require.NoError(t, err)
	require.Nil(t, a)
	again := run(w, 0, authorASINCursor{})
	require.Zero(t, again.Added)
	require.Equal(t, 3, again.AlreadyCurrent)
	require.NoError(t, fence.RequireClean())
	require.Len(t, fence.Writes(), 3)
}

func TestAuthorASINBackfillLiveResume(t *testing.T) {
	s, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	s.WaitForWarmup()
	cat := database.NewCatalogStoreFromStore(s)
	var want []asinAddition
	for i, name := range []string{"Jane Smith", "Mary Jones", "Alice Green"} {
		a, err := s.CreateAuthor(name)
		require.NoError(t, err)
		asin := []string{"B000000001", "B000000002", "B000000003"}[i]
		require.NoError(t, cat.PutAuthorState(&database.CatalogAuthorState{Key: catalog.HarvestKey(name), AuthorASINs: []string{asin}}))
		want = append(want, asinAddition{asinClaim{a.ID, name, name}, asin})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var saved []byte
	checkpoints := 0
	checkpoint := func(v any) error {
		checkpoints++
		cursor := v.(authorASINCursor)
		require.Equal(t, want[:checkpoints], cursor.Result.Written)
		require.Equal(t, want[checkpoints-1].ASIN, cursor.AfterASIN)
		if checkpoints == 2 {
			data, err := json.Marshal(cursor)
			require.NoError(t, err)
			saved = data
			cancel()
		}
		return nil
	}
	partial, err := runAuthorASINBackfill(ctx, s, cat, s, s, authorASINParams{}, authorASINCursor{}, checkpoint)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 2, partial.Added)
	var cursor authorASINCursor
	require.NoError(t, json.Unmarshal(saved, &cursor))
	result, err := runAuthorASINBackfill(t.Context(), s, cat, s, s, authorASINParams{}, cursor, checkpoint)
	require.NoError(t, err)
	require.Equal(t, len(want), checkpoints)
	require.Equal(t, len(want), result.Added)
	require.Equal(t, want, result.Written)
	require.Zero(t, result.AlreadyCurrent)
}
