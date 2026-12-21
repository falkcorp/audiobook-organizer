// file: internal/audiobooks/purge_book_lock_test.go
// guid: 6954d897-edf4-44fc-960c-a780037f3479

package audiobooks

import (
	"context"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
)

// Purge family (purge-deleted, trash-cleanup): the purge holds each trashed
// book while it purges it. With "held" held, the same run purges "free" and
// waits on "held"; once "held" is released the run purges it too.
func TestPurgeWaitsOnlyForTheHeldBook(t *testing.T) {
	svc, store, _ := setupPurgeBoundary(t)
	softDeleted(t, store, "free", "/lib/free")
	softDeleted(t, store, "held", "/lib/held")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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

	type outcome struct {
		res *PurgeResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		days := 0
		res, err := svc.RunPurge(ctx, PurgeOptions{OlderThanDays: &days, Unattended: true})
		done <- outcome{res, err}
	}()

	for {
		if b, _ := store.GetBookByID("free"); b == nil {
			break
		}
		select {
		case o := <-done:
			t.Fatalf("the purge finished without purging the unrelated book: %+v %v", o.res, o.err)
		case <-ctx.Done():
			t.Fatal("the purge of an unrelated book waited for the held book")
		case <-time.After(5 * time.Millisecond):
		}
	}
	select {
	case o := <-done:
		t.Fatalf("the purge did not wait for the held book: %+v %v", o.res, o.err)
	case <-time.After(50 * time.Millisecond):
	}
	if b, _ := store.GetBookByID("held"); b == nil {
		t.Fatal("the held book was purged while it was held")
	}

	release()
	release = nil
	var o outcome
	select {
	case o = <-done:
	case <-ctx.Done():
		t.Fatal("the purge did not resume after the release")
	}
	if o.err != nil {
		t.Fatal(o.err)
	}
	if o.res.Purged != 2 {
		t.Errorf("Purged = %d, want 2: %+v", o.res.Purged, o.res)
	}
	if b, _ := store.GetBookByID("held"); b != nil {
		t.Error("the held book was not purged after its release")
	}
}
