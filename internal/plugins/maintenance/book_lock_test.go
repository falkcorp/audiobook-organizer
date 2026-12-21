// file: internal/plugins/maintenance/book_lock_test.go
// guid: 47db2e75-ad58-4287-a335-7fde112a9c32

package maintenance

import (
	"context"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestTitleBackfillWaitsOnlyForItsBook(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	release, err := booklock.Hold(ctx, "held")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	run := func(id string) <-chan error {
		p, _ := newTestPlugin([]database.Book{{ID: id, Title: "Chapter 03 - The Storm"}})
		done := make(chan error, 1)
		go func() { done <- p.runTitleBackfill(ctx, mustParams(false), &fakeReporter{}) }()
		return done
	}
	blocked := run("held")
	select {
	case err := <-run("free"):
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("unrelated book blocked")
	}
	select {
	case err := <-blocked:
		t.Fatalf("backfill bypassed hold: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	release = nil
	select {
	case err := <-blocked:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("backfill did not resume")
	}
}
