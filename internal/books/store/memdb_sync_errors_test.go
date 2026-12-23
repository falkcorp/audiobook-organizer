// file: internal/books/store/memdb_sync_errors_test.go
// guid: e3a4c428-2b9f-415e-81c0-4573ac4b7dc1

package store

import (
	"context"
	"testing"

	"github.com/hashicorp/go-memdb"
	"github.com/stretchr/testify/require"
)

// memStoreWithout is a MemStore whose schema lacks one table, so a lookup in it
// returns a real error from go-memdb.
func memStoreWithout(t *testing.T, table string) *MemStore {
	t.Helper()
	s := memdbSchema()
	delete(s.Tables, table)
	db, err := memdb.NewMemDB(s)
	require.NoError(t, err)
	return &MemStore{db: db}
}

// A delete whose lookup fails is not "row absent": the table is flagged, by name.
func TestDeleteHelpers_LookupErrorIsRecorded(t *testing.T) {
	cases := []struct {
		table string
		run   func(p *PebbleStore)
	}{
		{memTableBooks, func(p *PebbleStore) { p.DeleteBookFromMemDB(context.Background(), "b1") }},
		{memTableBookFiles, func(p *PebbleStore) { p.DeleteBookFileFromMemDB("f1") }},
		{memTableBookFiles, func(p *PebbleStore) { p.DeleteBookFilesFromMemDB([]string{"f1"}) }},
		{memTableAuthors, func(p *PebbleStore) { p.DeleteAuthorFromMemDB(1) }},
		{memTableSeries, func(p *PebbleStore) { p.DeleteSeriesFromMemDB(1) }},
		{memTableNarrators, func(p *PebbleStore) { p.DeleteNarratorFromMemDB(1) }},
		{memTableAuthorAliases, func(p *PebbleStore) { p.DeleteAuthorAliasFromMemDB(1) }},
		{memTableBlockedHashes, func(p *PebbleStore) { p.DeleteBlockedHashFromMemDB("abc") }},
	}
	for _, c := range cases {
		m := memStoreWithout(t, c.table)
		p := &PebbleStore{}
		p.memPtr.Store(m)
		if c.table == memTableBooks {
			// DeleteBook's junction deletes must still land.
			txn := m.db.Txn(true)
			require.NoError(t, txn.Insert(memTableBookAuthors, &BookAuthor{BookID: "b1", AuthorID: 1}))
			txn.Commit()
		}
		c.run(p)
		lost := m.LostRows()
		require.Equal(t, 1, lost[c.table], "table %s: %v", c.table, lost)
		require.Zero(t, lost[memTableUnknown], "table %s: %v", c.table, lost)
		if c.table == memTableBooks {
			obj, err := m.db.Txn(false).First(memTableBookAuthors, memIdxBookID, "b1")
			require.NoError(t, err)
			require.Nil(t, obj)
		}
	}
}

// An undecodable book_file row is recorded, and the rows that do decode are
// still written.
func TestUpsertBook_UndecodableBookFileIsRecorded(t *testing.T) {
	st, cleanup := setupPebbleTestDB(t)
	defer cleanup()
	p := st.(*PebbleStore)

	book, err := p.CreateBook(&Book{Title: "T", FilePath: "/tmp/t.m4b"})
	require.NoError(t, err)
	require.NoError(t, p.CreateBookFile(&BookFile{ID: "good", BookID: book.ID, FilePath: "/tmp/t.m4b"}))
	require.NoError(t, p.db.Set([]byte("book_file:"+book.ID+":bad"), []byte("{not json"), nil))

	files, bad, err := p.loadBookFilesForBookID(book.ID)
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, 1, bad)

	p.UpsertBookToMemDB(context.Background(), book)
	m := p.mem()
	require.Equal(t, 1, m.LostRows()[memTableBookFiles])
	obj, err := m.db.Txn(false).First(memTableBookFiles, memIdxID, "good")
	require.NoError(t, err)
	require.NotNil(t, obj)
}
