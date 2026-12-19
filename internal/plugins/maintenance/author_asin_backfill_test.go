// file: internal/plugins/maintenance/author_asin_backfill_test.go
// guid: 7da719f1-a639-49ae-8258-8c180b761aa6

package maintenance

import (
	"encoding/json"
	"github.com/falkcorp/mediacore/tasks"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/catalog"
)

func TestAuthorASINBackfill(t *testing.T) {
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	defer st.Close()
	cat := database.NewCatalogStoreFromStore(st)
	state := func(name, asin string, conflict bool) {
		require.NoError(t, cat.PutAuthorState(&database.CatalogAuthorState{Key: catalog.HarvestKey(name), AuthorASINs: []string{asin}, Conflict: conflict}))
	}
	author := func(name, asin string) int {
		a, e := st.CreateAuthor(name)
		require.NoError(t, e)
		if asin != "" {
			state(name, asin, false)
		}
		return a.ID
	}
	id := author("Mary Shelley", "B000000001")
	_, err = st.CreateAuthorAlias(id, "Mary Godwin", "pen_name")
	require.NoError(t, err)
	state("Mary Godwin", "B000000002", false)
	author("James Joyce", "B000000003")
	author("Jane Austen", "B000000003")
	author("Emily Bronte", "B000000004")
	held := author("Charlotte Bronte", "")
	_, err = st.AddAuthorASIN(held, "B000000004")
	require.NoError(t, err)
	author("Henry James", "")
	state("Henry James", "B000000005", true)
	gone := author("Samuel Clemens", "B000000006")
	survivor := author("Mark Twain", "")
	_, err = st.MergeDeleteAuthor(gone, survivor)
	require.NoError(t, err)
	gate := &booksGateRecorder{}
	def := authorASINBackfillKind(st, func(tasks.Kind) *tasks.Schedule { return nil })
	run := func(mode tasks.Mode) authorASINResult {
		_, rc := newT6G3Host(authorASINKind, mode, gate)
		raw, err := t6g3Run(t, def, rc, "{}")
		require.NoError(t, err)
		var result authorASINResult
		require.NoError(t, json.Unmarshal(raw, &result))
		return result
	}
	preview := run(tasks.ModePreview)
	require.Empty(t, gate.writes)
	require.Equal(t, 2, preview.TotalWouldAdd)
	require.Equal(t, 2, preview.TotalShared)
	require.Equal(t, 1, preview.SkippedConflict)
	require.Equal(t, "Mary Godwin", preview.WouldAdd[1].Source)
	for _, group := range preview.Shared {
		require.Len(t, group, 2)
	}
	a, err := st.FindAuthorByASIN("B000000001")
	require.NoError(t, err)
	require.Nil(t, a)
	live := run(tasks.ModeLive)
	require.Len(t, gate.writes, 2)
	require.Equal(t, preview.WouldAdd, live.Written)
	require.Equal(t, preview.Shared, live.Shared)
	require.Equal(t, 2, live.TotalWritten)
	for _, asin := range []string{"B000000001", "B000000002"} {
		a, err = st.FindAuthorByASIN(asin)
		require.NoError(t, err)
		require.NotNil(t, a)
		require.Equal(t, id, a.ID)
	}
	for _, asin := range []string{"B000000003", "B000000005", "B000000006"} {
		a, err = st.FindAuthorByASIN(asin)
		require.NoError(t, err)
		require.Nil(t, a)
	}
	require.Zero(t, run(tasks.ModeLive).TotalWritten)
}
