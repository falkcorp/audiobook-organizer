// file: internal/books/store/pebble_store_author_asin_test.go
// guid: 79dabfee-97e9-49af-ad97-323fbc676525

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuthorASIN_AddFindAndNormalize(t *testing.T) {
	st := newAuthorTestStore(t)
	a, err := st.CreateAuthor("Adrian Tchaikovsky")
	require.NoError(t, err)

	wrote, err := st.AddAuthorASIN(a.ID, " b002xlhs8q ")
	require.NoError(t, err)
	require.True(t, wrote)
	got, err := st.FindAuthorByASIN("B002XLHS8Q")
	require.NoError(t, err)
	require.Equal(t, a.ID, got.ID)
	require.Equal(t, []string{"B002XLHS8Q"}, got.ASINs)

	wrote, err = st.AddAuthorASIN(a.ID, "B002XLHS8Q")
	require.NoError(t, err)
	require.False(t, wrote, "already held")

	// A second Audible page for the same person is a second ASIN.
	_, err = st.AddAuthorASIN(a.ID, "B0000AAAAA")
	require.NoError(t, err)
	row, err := st.GetAuthorByID(a.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"B0000AAAAA", "B002XLHS8Q"}, row.ASINs)
	require.Equal(t, "Adrian Tchaikovsky", row.Name)

	_, err = st.AddAuthorASIN(a.ID, "not-an-asin")
	require.ErrorIs(t, err, ErrInvalidAuthorASIN)
	miss, err := st.FindAuthorByASIN("B999999999")
	require.NoError(t, err)
	require.Nil(t, miss)
	miss, err = st.FindAuthorByASIN("")
	require.NoError(t, err)
	require.Nil(t, miss)
}

// Two rows for one Audible person: the second claim is refused, so the pair
// shows up as a merge to make instead of one id naming two authors.
func TestAuthorASIN_TwoAuthorsCannotShareOne(t *testing.T) {
	st := newAuthorTestStore(t)
	a, err := st.CreateAuthor("J. R. R. Tolkien")
	require.NoError(t, err)
	b, err := st.CreateAuthor("JRR Tolkien Estate")
	require.NoError(t, err)
	_, err = st.AddAuthorASIN(a.ID, "B000AQ0842")
	require.NoError(t, err)

	_, err = st.AddAuthorASIN(b.ID, "B000AQ0842")
	require.ErrorIs(t, err, ErrAuthorASINTaken)
	row, err := st.GetAuthorByID(b.ID)
	require.NoError(t, err)
	require.Empty(t, row.ASINs)
	got, err := st.FindAuthorByASIN("B000AQ0842")
	require.NoError(t, err)
	require.Equal(t, a.ID, got.ID)
}

// A merge leaves the index on the merged-away id; the tombstone resolves it
// to the survivor, and the survivor may record it without a conflict.
func TestAuthorASIN_MergedAwayAuthorResolvesToSurvivor(t *testing.T) {
	st := newAuthorTestStore(t)
	from, err := st.CreateAuthor("Robert Galbraith")
	require.NoError(t, err)
	into, err := st.CreateAuthor("J. K. Rowling")
	require.NoError(t, err)
	_, err = st.AddAuthorASIN(from.ID, "B00F1RHLXO")
	require.NoError(t, err)

	_, err = st.MergeDeleteAuthor(from.ID, into.ID)
	require.NoError(t, err)

	got, err := st.FindAuthorByASIN("B00F1RHLXO")
	require.NoError(t, err)
	require.Equal(t, into.ID, got.ID)

	wrote, err := st.AddAuthorASIN(into.ID, "B00F1RHLXO")
	require.NoError(t, err)
	require.True(t, wrote, "recorded on the survivor's row")
	row, err := st.GetAuthorByID(into.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"B00F1RHLXO"}, row.ASINs)
	v, err := st.getValueCopy(authorASINKey("B00F1RHLXO"))
	require.NoError(t, err)
	require.Equal(t, itoaBytes(from.ID), v, "index still names the merged id, for the undo")

	// Adding to the merged-away id itself is refused.
	_, err = st.AddAuthorASIN(from.ID, "B0000BBBBB")
	require.ErrorIs(t, err, ErrAuthorNotLive)
}

func TestAuthorASIN_DeleteFreesItAndStaleEntriesAreTakenOver(t *testing.T) {
	st := newAuthorTestStore(t)
	a, err := st.CreateAuthor("Gone Author")
	require.NoError(t, err)
	_, err = st.AddAuthorASIN(a.ID, "B0000CCCCC")
	require.NoError(t, err)
	require.NoError(t, st.DeleteAuthor(a.ID))
	got, err := st.FindAuthorByASIN("B0000CCCCC")
	require.NoError(t, err)
	require.Nil(t, got)
	v, err := st.getValueCopy(authorASINKey("B0000CCCCC"))
	require.NoError(t, err)
	require.Nil(t, v, "delete removed the index entry")

	// A survivor deleted after a merge leaves a stale entry on the merged id.
	from, err := st.CreateAuthor("Stale From")
	require.NoError(t, err)
	into, err := st.CreateAuthor("Stale Into")
	require.NoError(t, err)
	_, err = st.AddAuthorASIN(from.ID, "B0000DDDDD")
	require.NoError(t, err)
	_, err = st.MergeDeleteAuthor(from.ID, into.ID)
	require.NoError(t, err)
	require.NoError(t, st.DeleteAuthor(into.ID))
	got, err = st.FindAuthorByASIN("B0000DDDDD")
	require.NoError(t, err)
	require.Nil(t, got)

	c, err := st.CreateAuthor("Stale Taker")
	require.NoError(t, err)
	wrote, err := st.AddAuthorASIN(c.ID, "B0000DDDDD")
	require.NoError(t, err)
	require.True(t, wrote)
	got, err = st.FindAuthorByASIN("B0000DDDDD")
	require.NoError(t, err)
	require.Equal(t, c.ID, got.ID)
}

// A rename keeps the ASINs (the row is rewritten whole).
func TestAuthorASIN_SurvivesRename(t *testing.T) {
	st := newAuthorTestStore(t)
	a, err := st.CreateAuthor("Old Name")
	require.NoError(t, err)
	_, err = st.AddAuthorASIN(a.ID, "B0000EEEEE")
	require.NoError(t, err)
	require.NoError(t, st.UpdateAuthorName(a.ID, "New Name"))
	got, err := st.FindAuthorByASIN("B0000EEEEE")
	require.NoError(t, err)
	require.Equal(t, "New Name", got.Name)
	require.Equal(t, []string{"B0000EEEEE"}, got.ASINs)
}

func itoaBytes(n int) []byte { return nameIndexOwner(n) }
