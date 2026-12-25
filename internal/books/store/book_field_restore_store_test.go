// file: internal/books/store/book_field_restore_store_test.go
// guid: e8158116-db1d-4476-a338-542764233dc9

package store

import (
	"reflect"
	"testing"
)

// Restoring "" must survive the store write for every text field: the store
// puts a stored value back over a nil it takes for "not loaded", so a field it
// guards that way has to be emptied to "" instead of nil.
func TestRestoreRenderedBookField_EmptySurvivesTheStoreWrite(t *testing.T) {
	store, err := NewPebbleStoreInMemory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.WaitForWarmup()
	t.Cleanup(func() { _ = store.Close() })
	tested := 0
	for _, name := range TrackedBookFields() {
		f, err := bookFieldByJSON(&Book{}, name)
		if err != nil {
			t.Fatal(err)
		}
		if f.Type() != reflect.TypeFor[*string]() || name == "merged_into_book_id" || name == "file_path" {
			continue
		}
		tested++
		book, err := store.CreateBook(&Book{Title: name, FilePath: "/library/" + name + ".m4b", Format: "m4b"})
		if err != nil {
			t.Fatal(err)
		}
		set := func(value string) {
			t.Helper()
			if _, err := store.ModifyBook(book.ID, func(b *Book) error { return RestoreRenderedBookField(b, name, value) }); err != nil {
				t.Fatalf("%s: write %q: %v", name, value, err)
			}
		}
		set("value")
		set("")
		got, err := store.GetBookByID(book.ID)
		if err != nil {
			t.Fatal(err)
		}
		if s, err := RenderBookField(got, name); err != nil || s != "" {
			t.Errorf("%s: restored to %q (%v), want empty", name, s, err)
		}
	}
	if tested < 20 {
		t.Fatalf("only %d text fields tested", tested)
	}
}
