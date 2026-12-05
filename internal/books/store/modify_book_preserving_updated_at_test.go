// file: internal/books/store/modify_book_preserving_updated_at_test.go
// version: 1.0.0
// guid: c3a96f02-71d8-4b5e-8e40-5f1b2d7a9c68
// last-edited: 2026-12-02

package store

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// tick separates two writes by more than the clock's resolution, so "UpdatedAt
// did not move" and "UpdatedAt moved" are told apart by real time and not by
// two stamps that happened to coincide.
func tick() { time.Sleep(5 * time.Millisecond) }

func preservingTestBook(t *testing.T, s *PebbleStore, path string) *Book {
	t.Helper()
	b, err := s.CreateBook(&Book{Title: "Batman: Hush", FilePath: path})
	if err != nil {
		t.Fatal(err)
	}
	row, err := s.GetBookByID(b.ID)
	if err != nil || row == nil || row.UpdatedAt == nil {
		t.Fatalf("seed row: %v %v", row, err)
	}
	return row
}

// The option's whole contract: the evidence field is written and UpdatedAt is
// byte-for-byte the stored value, so a book metadata.batch-save had already
// written to its files is still "not changed since" (UpdatedAt not after
// LastWrittenAt) after the write.
func TestModifyBookPreservingUpdatedAt_WritesTheFieldAndKeepsUpdatedAt(t *testing.T) {
	s := newAtPathStore(t)
	defer s.Close()
	seed := preservingTestBook(t, s, "/preserve/a")

	// batch-save wrote the book's files: LastWrittenAt is after the row's
	// UpdatedAt. (SetLastWrittenAt stamps UpdatedAt itself, so the written time
	// is set ahead of it rather than read off the clock.)
	tick()
	written := time.Now().Add(time.Minute)
	if err := s.SetLastWrittenAt(seed.ID, written); err != nil {
		t.Fatal(err)
	}
	before, _ := s.GetBookByID(seed.ID)
	if before.LastWrittenAt == nil || before.UpdatedAt.After(*before.LastWrittenAt) {
		t.Fatalf("precondition: the book must read as already written: updated %v, last written %v", before.UpdatedAt, before.LastWrittenAt)
	}

	tick()
	got, err := s.ModifyBookPreservingUpdatedAt(seed.ID, func(b *Book) error {
		b.NameIdentifiers = &NameIdentifiers{ASIN: "B0BATMAN01", ASINSource: "file_name"}
		return nil
	})
	if err != nil || got == nil {
		t.Fatalf("write: %v, %v", got, err)
	}
	if got.UpdatedAt == nil || !got.UpdatedAt.Equal(*before.UpdatedAt) {
		t.Fatalf("returned row moved UpdatedAt: %v -> %v", before.UpdatedAt, got.UpdatedAt)
	}
	after, _ := s.GetBookByID(seed.ID)
	if after.NameIdentifiers == nil || after.NameIdentifiers.ASIN != "B0BATMAN01" {
		t.Fatalf("field not written: %+v", after.NameIdentifiers)
	}
	if after.UpdatedAt == nil || !after.UpdatedAt.Equal(*before.UpdatedAt) {
		t.Fatalf("stored UpdatedAt moved: %v -> %v", before.UpdatedAt, after.UpdatedAt)
	}
	// What batch-save reads (internal/server/batch_save_op.go): still skipped.
	if after.LastWrittenAt == nil || after.UpdatedAt.After(*after.LastWrittenAt) {
		t.Fatalf("the write made the book look changed since its files were written: updated %v, last written %v", after.UpdatedAt, after.LastWrittenAt)
	}
}

// The default is unchanged: ModifyBook still stamps UpdatedAt, with the same
// callback, so the option is the only thing that decides it.
func TestModifyBook_StillBumpsUpdatedAt(t *testing.T) {
	s := newAtPathStore(t)
	defer s.Close()
	seed := preservingTestBook(t, s, "/preserve/default")

	tick()
	got, err := s.ModifyBook(seed.ID, func(b *Book) error {
		b.NameIdentifiers = &NameIdentifiers{ASIN: "B0BATMAN01"}
		return nil
	})
	if err != nil || got == nil {
		t.Fatalf("write: %v, %v", got, err)
	}
	after, _ := s.GetBookByID(seed.ID)
	if after.UpdatedAt == nil || !after.UpdatedAt.After(*seed.UpdatedAt) {
		t.Fatalf("ModifyBook must stamp UpdatedAt: %v -> %v", seed.UpdatedAt, after.UpdatedAt)
	}
}

// The stored stamp wins over whatever the callback leaves on the row, so a
// callback cannot reintroduce a stamp (or a nil) through the row it is handed.
func TestModifyBookPreservingUpdatedAt_IgnoresAStampTheCallbackSets(t *testing.T) {
	s := newAtPathStore(t)
	defer s.Close()
	seed := preservingTestBook(t, s, "/preserve/callback")

	later := seed.UpdatedAt.Add(time.Hour)
	if _, err := s.ModifyBookPreservingUpdatedAt(seed.ID, func(b *Book) error {
		b.UpdatedAt = &later
		b.Title = "Batman: Year One"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	after, _ := s.GetBookByID(seed.ID)
	if after.Title != "Batman: Year One" {
		t.Fatalf("the rest of the row was not written: %q", after.Title)
	}
	if !after.UpdatedAt.Equal(*seed.UpdatedAt) {
		t.Fatalf("a callback-set stamp was kept: %v, stored was %v", after.UpdatedAt, seed.UpdatedAt)
	}
}

// ModifyBook's other contracts hold through the option: ErrSkipBookWrite writes
// nothing and returns the row as read, a missing book is (nil, nil) without
// calling fn, and any other callback error aborts the write and comes back as-is.
func TestModifyBookPreservingUpdatedAt_KeepsModifyBookContracts(t *testing.T) {
	s := newAtPathStore(t)
	defer s.Close()
	seed := preservingTestBook(t, s, "/preserve/contracts")

	got, err := s.ModifyBookPreservingUpdatedAt(seed.ID, func(b *Book) error {
		b.Title = "must not persist"
		return ErrSkipBookWrite
	})
	if err != nil || got == nil {
		t.Fatalf("skip: %v, %v", got, err)
	}
	if row, _ := s.GetBookByID(seed.ID); row.Title != "Batman: Hush" {
		t.Fatalf("ErrSkipBookWrite wrote: %q", row.Title)
	}

	boom := errors.New("boom")
	if got, err := s.ModifyBookPreservingUpdatedAt(seed.ID, func(b *Book) error { b.Title = "x"; return boom }); got != nil || !errors.Is(err, boom) {
		t.Fatalf("callback error: %v, %v", got, err)
	}
	if row, _ := s.GetBookByID(seed.ID); row.Title != "Batman: Hush" {
		t.Fatalf("an aborted write persisted: %q", row.Title)
	}

	called := false
	got, err = s.ModifyBookPreservingUpdatedAt("no-such-book", func(*Book) error { called = true; return nil })
	if got != nil || err != nil || called {
		t.Fatalf("missing book: %v, %v, called=%v; want nil, nil, false", got, err, called)
	}
}

// Concurrency is unchanged: the option shares ModifyBook's stripe and read
// under it, so writers using either entry point on one book lose no update.
// Half the writers use each; each increments one counter and sets its own field.
func TestModifyBookPreservingUpdatedAt_ConcurrentWithModifyBookLosesNothing(t *testing.T) {
	s := newAtPathStore(t)
	defer s.Close()
	seed, err := s.CreateBook(&Book{Title: "Batman: Hush", FilePath: "/preserve/concurrent", Duration: new(0)})
	if err != nil {
		t.Fatal(err)
	}
	const workers, iters = 8, 25

	withDeadline(t, 60*time.Second, "mixed ModifyBook writers", func() {
		var wg sync.WaitGroup
		for g := range workers {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				write := s.ModifyBook
				if g%2 == 1 {
					write = s.ModifyBookPreservingUpdatedAt
				}
				for i := range iters {
					if _, err := write(seed.ID, func(row *Book) error {
						n := *row.Duration + 1
						row.Duration = &n
						row.Publisher = new(fmt.Sprintf("g%d-%d", g, i))
						return nil
					}); err != nil {
						t.Error(err)
						return
					}
				}
			}(g)
		}
		wg.Wait()
	})
	row, _ := s.GetBookByID(seed.ID)
	if row.Duration == nil || *row.Duration != workers*iters {
		t.Fatalf("counter = %v, want %d: a write was lost between ModifyBook and the option", row.Duration, workers*iters)
	}
}

// Writers that all use the option never move the stamp, however many run.
func TestModifyBookPreservingUpdatedAt_ConcurrentWritersNeverMoveUpdatedAt(t *testing.T) {
	s := newAtPathStore(t)
	defer s.Close()
	seed := preservingTestBook(t, s, "/preserve/concurrent-only")

	withDeadline(t, 60*time.Second, "concurrent preserving writers", func() {
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				for i := range 10 {
					if _, err := s.ModifyBookPreservingUpdatedAt(seed.ID, func(row *Book) error {
						row.Publisher = new(fmt.Sprintf("g%d-%d", g, i))
						return nil
					}); err != nil {
						t.Error(err)
						return
					}
				}
			}(g)
		}
		wg.Wait()
	})
	row, _ := s.GetBookByID(seed.ID)
	if !row.UpdatedAt.Equal(*seed.UpdatedAt) {
		t.Fatalf("UpdatedAt moved under concurrent preserving writes: %v -> %v", seed.UpdatedAt, row.UpdatedAt)
	}
}

// A consumer resolves the capability with AsCapability: it is found on the
// store, through a decorator that opts into unwrapping, and not through one
// that does not (the live run then refuses instead of stamping).
func TestBookModifierPreservingUpdatedAt_ResolvesLikeACapability(t *testing.T) {
	s := newAtPathStore(t)
	defer s.Close()

	if _, ok := AsCapability[BookModifierPreservingUpdatedAt](s); !ok {
		t.Fatal("PebbleStore does not resolve")
	}
	if _, ok := AsCapability[BookModifierPreservingUpdatedAt](&concreteDecorator{Store: s}); !ok {
		t.Fatal("not resolved through an unwrapping decorator")
	}
	if _, ok := AsCapability[BookModifierPreservingUpdatedAt](&opaqueDecorator{Store: s}); ok {
		t.Fatal("resolved through an opaque decorator")
	}
	if _, ok := AsCapability[BookModifierPreservingUpdatedAt](&MockStore{}); !ok {
		t.Fatal("MockStore does not resolve")
	}
}

// MockStore: with no override the option is ModifyBook; an override wins.
func TestMockStore_ModifyBookPreservingUpdatedAt(t *testing.T) {
	m := &MockStore{}
	stored := &Book{ID: "b1", Title: "Batman: Hush"}
	m.GetBookByIDFunc = func(string) (*Book, error) { c := *stored; return &c, nil }
	m.UpdateBookFunc = func(_ string, b *Book) (*Book, error) { stored = b; return b, nil }
	if _, err := m.ModifyBookPreservingUpdatedAt("b1", func(b *Book) error { b.Title = "Batman: Year One"; return nil }); err != nil || stored.Title != "Batman: Year One" {
		t.Fatalf("default: %v %+v", err, stored)
	}
	called := false
	m.ModifyBookPreservingUpdatedAtFunc = func(string, func(*Book) error) (*Book, error) { called = true; return nil, nil }
	if _, err := m.ModifyBookPreservingUpdatedAt("b1", nil); err != nil || !called {
		t.Fatal("override not used")
	}
}
