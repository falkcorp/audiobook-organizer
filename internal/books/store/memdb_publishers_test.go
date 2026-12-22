// file: internal/books/store/memdb_publishers_test.go
// guid: 5f13adea-b813-4603-b33a-04ed071ab5f4

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The memdb and the row scan must name the same books, trashed ones included,
// and the memdb must follow an edit at once: a merge finds its books here.
func TestBookPublisherRefs_MemDBAndScanAgree(t *testing.T) {
	st, cleanup := setupPebbleTestDB(t)
	defer cleanup()
	p, ok := st.(*PebbleStore)
	require.True(t, ok)

	yes, tantor, padded, blank := true, "Tantor Audio", "Recorded Books ", " "
	var ids []string
	for i, b := range []*Book{
		{Title: "one", Publisher: &tantor},
		{Title: "two", Publisher: &padded},
		{Title: "trashed", Publisher: &tantor, MarkedForDeletion: &yes},
		{Title: "blank", Publisher: &blank},
		{Title: "none"},
	} {
		b.FilePath = "/lib/" + string(rune('a'+i)) + ".m4b"
		got, err := p.CreateBook(b)
		require.NoError(t, err)
		ids = append(ids, got.ID)
	}
	p.WaitForWarmup()
	require.True(t, p.IsMemReady())

	agree := func(want map[string]string) {
		t.Helper()
		scan, err := p.scanBookPublisherRefs()
		require.NoError(t, err)
		mem, err := p.mem().BookPublisherRefs()
		require.NoError(t, err)
		require.Equal(t, scan, mem)
		got := map[string]string{}
		for _, r := range mem {
			got[r.BookID] = r.Publisher
			require.Equal(t, r.BookID == ids[2], r.Trashed)
		}
		require.Equal(t, want, got)
	}
	one, err := p.GetBookByID(ids[1])
	require.NoError(t, err)
	agree(map[string]string{ids[0]: tantor, ids[1]: *one.Publisher, ids[2]: tantor})

	podium := "Podium Audio"
	_, err = p.ModifyBook(ids[0], func(b *Book) error { b.Publisher = &podium; return nil })
	require.NoError(t, err)
	agree(map[string]string{ids[0]: podium, ids[1]: *one.Publisher, ids[2]: tantor})
}
