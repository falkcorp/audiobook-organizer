// file: internal/books/store/book_shared_rows.go
// guid: 3af3358a-ed21-4a39-a1e7-3cb0109273af

package store

import (
	"reflect"
	"time"
)

// SharedBookRowReader is the optional capability SharedBookRows uses to find
// the row already in memory. Obtained with AsCapability (a read; the search
// decorator overrides only writes), not added to Store.
type SharedBookRowReader interface {
	// SharedBookRow returns the in-memory row equal to lean, or nil. The row
	// belongs to the store: the caller must never modify it.
	SharedBookRow(lean *Book) *Book
}

// SharedBookRows reduces books for a caller that keeps many of them for a long
// time and only reads them. Each result is the book without the fields the
// in-memory library leaves out (stripBookForMemdb: Description, VersionNotes
// and the book signature), and is the in-memory row itself when s holds an
// equal one, so keeping it costs a pointer and not a second copy of the book.
//
// The rows are shared with the store: they must never be modified. A row that
// has changed since books was read (or that memdb does not hold) is not
// substituted, so the result always says what books said.
func SharedBookRows(s any, books []Book) []*Book {
	r, _ := AsCapability[SharedBookRowReader](s)
	out := make([]*Book, len(books))
	for i := range books {
		out[i] = stripBookForMemdb(&books[i])
		if r == nil {
			continue
		}
		if row := r.SharedBookRow(out[i]); row != nil {
			out[i] = row
		}
	}
	return out
}

// SharedBookRow implements SharedBookRowReader; nil while memdb is not
// published.
func (p *PebbleStore) SharedBookRow(lean *Book) *Book {
	m := p.mem()
	if m == nil {
		return nil
	}
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First(memTableBooks, memIdxID, lean.ID)
	if err != nil || raw == nil {
		return nil // the caller keeps its own copy, which is as good
	}
	if row := raw.(*Book); sameBookRow(row, lean) {
		return row
	}
	return nil
}

var timePtrType = reflect.TypeFor[*time.Time]()

// sameBookRow reports whether a and b hold the same values. Times are compared
// as instants: the row of a book written since startup carries the writer's
// time.Time (its zone pointer and monotonic reading), which reflect.DeepEqual
// tells apart from the same time read back from Pebble.
func sameBookRow(a, b *Book) bool {
	av, bv := reflect.ValueOf(a).Elem(), reflect.ValueOf(b).Elem()
	for i := range av.NumField() {
		af, bf := av.Field(i), bv.Field(i)
		if af.Type() == timePtrType {
			at, bt := af.Interface().(*time.Time), bf.Interface().(*time.Time)
			if (at == nil) != (bt == nil) || (at != nil && !at.Equal(*bt)) {
				return false
			}
			continue
		}
		if !reflect.DeepEqual(af.Interface(), bf.Interface()) {
			return false
		}
	}
	return true
}
