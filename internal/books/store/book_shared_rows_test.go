// file: internal/books/store/book_shared_rows_test.go
// guid: 50b0742b-f20f-4886-994f-3bdcdbfafdbc

package store

import (
	"reflect"
	"testing"
)

// TestSharedBookRows: a book memdb holds is served as memdb's own row, without
// the stripped fields; one that differs from memdb's row, and every book of a
// store without memdb, is the caller's own copy and says what was read.
func TestSharedBookRows(t *testing.T) {
	p := seedTrash(t, 3, 1)
	p.WaitForWarmup()
	desc := "a long description"
	if _, err := p.ModifyBook("b001", func(b *Book) error { b.Description = &desc; return nil }); err != nil {
		t.Fatal(err)
	}
	books, err := p.GetBooksByIDs([]string{"b000", "b001", "b002"})
	if err != nil || len(books) != 3 {
		t.Fatal(len(books), err)
	}
	if books[1].Description == nil {
		t.Fatal("the read book has no description to strip")
	}
	books[2].Title = "read before a retitle"

	got := SharedBookRows(p, books)
	again := SharedBookRows(p, books)
	if got[0] != again[0] || got[1] != again[1] {
		t.Error("an unchanged book, or one written since startup, is not memdb's own row")
	}
	if got[2] == again[2] {
		t.Error("a book that differs from memdb's row was served as that row")
	}
	for i := range books {
		if want := stripBookForMemdb(&books[i]); !sameBookRow(got[i], want) {
			t.Errorf("book %d = %+v, want %+v", i, got[i], want)
		}
	}
	if books[1].Description == nil {
		t.Error("the caller's book was modified")
	}
	// Every field takes part in the comparison.
	for i := range reflect.TypeFor[Book]().NumField() {
		f := reflect.TypeFor[Book]().Field(i)
		changed := *got[0]
		v := reflect.ValueOf(&changed).Elem().Field(i)
		switch v.Kind() {
		case reflect.Pointer:
			if v.IsNil() {
				v.Set(reflect.New(f.Type.Elem()))
			} else {
				v.SetZero()
			}
		case reflect.Slice:
			v.Set(reflect.MakeSlice(f.Type, v.Len()+1, v.Len()+1))
		case reflect.String:
			v.SetString(v.String() + "x")
		case reflect.Bool:
			v.SetBool(!v.Bool())
		case reflect.Map:
			m := reflect.MakeMap(f.Type)
			m.SetMapIndex(reflect.Zero(f.Type.Key()), reflect.Zero(f.Type.Elem()))
			v.Set(m)
		case reflect.Int:
			v.SetInt(v.Int() + 1)
		default:
			t.Fatalf("field %s: teach this test to change a %s", f.Name, v.Kind())
		}
		if sameBookRow(got[0], &changed) {
			t.Errorf("a different %s is not noticed", f.Name)
		}
	}

	own := SharedBookRows(nil, books)
	for i := range books {
		if want := stripBookForMemdb(&books[i]); own[i] == got[0] || !reflect.DeepEqual(own[i], want) {
			t.Errorf("without a store: book %d = %+v, want %+v", i, own[i], want)
		}
	}
}
