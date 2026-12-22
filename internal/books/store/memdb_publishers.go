// file: internal/books/store/memdb_publishers.go
// guid: 1338d7f0-3254-45c6-8005-282660714765

package store

import "fmt"

// BookPublisherRefs is the memdb twin of PebbleStore.scanBookPublisherRefs: the
// same rows, trashed ones included, in the same order. It errors when the memdb
// does not hold every book.
func (m *MemStore) BookPublisherRefs() ([]BookPublisherRef, error) {
	if err := m.requireTablesComplete("book publishers", memTableBooks); err != nil {
		return nil, err
	}
	txn := m.db.Txn(false)
	defer txn.Abort()
	iter, err := txn.Get(memTableBooks, memIdxID)
	if err != nil {
		return nil, fmt.Errorf("memdb book publishers: %w", err)
	}
	var out []BookPublisherRef
	for obj := iter.Next(); obj != nil; obj = iter.Next() {
		b := obj.(*Book)
		if ref, ok := newBookPublisherRef(b.ID, b.Publisher, b.MarkedForDeletion); ok {
			out = append(out, ref)
		}
	}
	return out, nil
}
