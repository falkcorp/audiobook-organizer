// file: internal/books/store/test_helpers_test.go
// guid: fa1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d

// NOTE(fable5 T022): setupTestDB previously created a SQLiteStore. It now
// creates a PebbleStore so all callers across the database test package
// continue to compile without changes to each individual test file.

package store

import "testing"

// setupTestDB creates a temporary PebbleStore for unit tests.
// It replaces the legacy SQLiteStore factory that was removed in fable5 T022.
func setupTestDB(t *testing.T) (Store, func()) {
	t.Helper()
	store, err := NewPebbleStoreInMemory("db")
	if err != nil {
		t.Fatalf("setupTestDB: NewPebbleStoreInMemory: %v", err)
	}
	return store, func() { _ = store.Close() }
}
