// file: internal/server/author_undo_displayed_name_test.go
// guid: a186147c-5546-4eb4-b6e6-50938825db5f

package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/entities"
)

// Undoing an author merge or an author-to-narrator reclassify puts back the
// name each book displayed, also where it differed from the linked author's.
func TestAuthorUndo_RestoresTheDisplayedAuthor(t *testing.T) {
	for name, run := range map[string]func(t *testing.T, w *undoWorld, opID string){
		"merge": func(t *testing.T, w *undoWorld, opID string) {
			def := relinkOpDef(t, newRelinkOpServer(w.st).RegisterAuthorMergeOp, "entities.author-merge")
			raw, err := json.Marshal(entities.AuthorMergeOpParams{KeepID: w.keep.ID, MergeIDs: []int{w.from.ID}, KeepName: w.keep.Name})
			require.NoError(t, err)
			require.NoError(t, def.Run(context.Background(), raw, &opReporter{id: opID}))
		},
		"reclassify": func(t *testing.T, w *undoWorld, opID string) {
			require.NoError(t, runReclassifyOp(t, newRelinkOpServer(w.st), nil, opID, w.from.ID))
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newUndoWorld(t)
			shown := &database.Author{ID: w.from.ID, Name: "The Name On The Book"}
			_, err := w.st.SeedLegacyBookRowForTest(w.soloBook, func(b *database.Book) error { b.Author = shown; return nil })
			require.NoError(t, err)
			opID := "op-displayed-" + name
			run(t, w, opID)
			moved, err := w.st.GetBookByID(w.soloBook)
			require.NoError(t, err)
			require.NotEqual(t, w.from.ID, *moved.AuthorID)

			res, err := revertOp(t, w.st, opID)
			require.NoError(t, err)
			require.Zero(t, res.Failed)
			w.requireRestored(t)
			back, err := w.st.GetBookByID(w.soloBook)
			require.NoError(t, err)
			require.NotNil(t, back.Author)
			require.Equal(t, shown.Name, back.Author.Name)
		})
	}
}
