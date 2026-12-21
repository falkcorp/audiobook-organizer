// file: internal/plugins/deluge/book_locks_test.go
// guid: f4045789-316d-411e-bcb9-850dd636eb2a

package deluge

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/mediacore/tasks"
)

// TestCentralize_WaitsOnlyForTheHeldBook: another job holds book B. The
// centralize run imports book A's file meanwhile, waits for B, and imports
// B's file once B is released.
func TestCentralize_WaitsOnlyForTheHeldBook(t *testing.T) {
	poisonGlobals(t)
	f := newCenFixture(t, "A one.mp3", "B two.mp3")
	require.Equal(t, "book-A", f.rows[0].BookID)
	require.Equal(t, "book-B", f.rows[1].BookID)

	release, err := booklock.Hold(context.Background(), "book-B")
	require.NoError(t, err)
	released := false
	defer func() {
		if !released {
			release()
		}
	}()

	st := newCenStore(f)
	m := st.mock()
	w := &recWriter{modify: m.ModifyBookFileFunc, update: m.UpdateBookFileFunc}
	libroot.SetProtectedPathsForTest(t)
	deps := KindDeps{RootDir: func() string { return f.root }, Store: guardedStoreOf(t, m), NewWriter: w.factory, Config: &config.Config{}}
	def := byKind(t, (&Plugin{}).Kinds(deps, nil), centralizeKind)

	done := make(chan error, 1)
	go func() {
		_, _, rerr := runKindResult(t, def, tasks.ModeLive, &sentinelWriter{}, "")
		done <- rerr
	}()

	updated := func(id string) bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		_, ok := st.updated[id]
		return ok
	}
	require.Eventually(t, func() bool { return updated("bf-A one.mp3") }, 10*time.Second, 5*time.Millisecond,
		"book A's file is imported while book B is held")
	time.Sleep(50 * time.Millisecond)
	require.False(t, updated("bf-B two.mp3"), "book B's file waits for its book")
	select {
	case rerr := <-done:
		t.Fatalf("the run finished while book B was held: %v", rerr)
	default:
	}

	release()
	released = true
	select {
	case rerr := <-done:
		require.NoError(t, rerr)
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not finish after book B was released")
	}
	require.True(t, updated("bf-B two.mp3"), "book B's file is imported once its book is free")
}
