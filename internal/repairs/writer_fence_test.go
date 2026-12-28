// file: internal/repairs/writer_fence_test.go
// guid: 9d3f6b21-7a4e-4c58-b1d0-2e8f5c7a3b96

package repairs

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// memFiles is a book_file store: rows by id, each on one book.
type memFiles struct {
	// The nil reader only makes the fake resolve as a RetiredBookFileReader;
	// GetBookFileByPathIncludingRetired below is the one method the writer reads.
	database.RetiredBookFileReader

	mu         sync.Mutex
	rows       map[string]*database.BookFile
	recomputes int
}

func (m *memFiles) GetBookFileByID(bookID, fileID string) (*database.BookFile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[fileID]
	if !ok || r.BookID != bookID {
		return nil, nil
	}
	c := *r
	return &c, nil
}

func (m *memFiles) ModifyBookFile(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[fileID]
	if !ok || r.BookID != bookID {
		return nil, nil
	}
	c := *r
	if err := fn(&c); err != nil {
		return nil, err
	}
	*r = c
	return &c, nil
}

// GetBookFileByPathIncludingRetired: this fake never holds a retired row unless a
// test wraps it to say otherwise (retiredPathFiles), so its plain path getter is
// the complete answer.
func (m *memFiles) GetBookFileByPathIncludingRetired(filePath string) (*database.BookFile, error) {
	return m.GetBookFileByPath(filePath)
}

// GetBookFileByPath names the row holding a path's single-owner key (the
// first row naming it here; the tests never put two rows on one path).
func (m *memFiles) GetBookFileByPath(filePath string) (*database.BookFile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		if r.FilePath == filePath {
			c := *r
			return &c, nil
		}
	}
	return nil, nil
}

func (m *memFiles) MoveBookFilesToBook(fileIDs []string, source, target string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range fileIDs {
		r, ok := m.rows[id]
		if !ok || r.BookID != source {
			return fmt.Errorf("book_file %s is not on %s", id, source)
		}
		r.BookID = target
	}
	return nil
}

func (m *memFiles) RecomputeBookAggregates(string) error {
	m.mu.Lock()
	m.recomputes++
	m.mu.Unlock()
	return nil
}

// fileGroupFixer consolidates fragments onto a survivor with ONLY book_file
// writes and aggregate recomputes, never a Modify: per fragment it moves the
// file (MoveBookFiles: journal beats), renumbers its track (SetTrackNumber:
// Step, journal beats) and recomputes the survivor (Recompute: its own
// beat), the shape of a fragment group row. between runs before each write
// so the test can move the lease clock.
type fileGroupFixer struct {
	survivor string
	frags    []string
	between  func()
}

func (f *fileGroupFixer) ID() string          { return "file-group" }
func (f *fileGroupFixer) Title() string       { return "File group" }
func (f *fileGroupFixer) Description() string { return "test fixer" }
func (f *fileGroupFixer) Meta() Meta          { return Meta{} }

func (f *fileGroupFixer) row() Row {
	return Row{RowID: "g", BookIDs: append([]string{f.survivor}, f.frags...), Title: "g", Reason: "fragments",
		Risk: RiskLow, Fingerprint: "fp:g"}
}

func (f *fileGroupFixer) Plan(context.Context, json.RawMessage, Reporter) ([]Row, error) {
	return []Row{f.row()}, nil
}

func (f *fileGroupFixer) Replan(context.Context, json.RawMessage, Row, Reporter) (Row, error) {
	return f.row(), nil
}

func (f *fileGroupFixer) Apply(_ context.Context, w *Writer, _ Row) error {
	steps := 0
	partial := func(err error) error {
		if steps == 0 {
			return err
		}
		return fmt.Errorf("%w: after %d step(s): %w", ErrPartiallyApplied, steps, err)
	}
	for i, frag := range f.frags {
		f.between()
		if err := w.MoveBookFiles([]string{"bf-" + frag}, frag, f.survivor); err != nil {
			return partial(err)
		}
		steps++
		f.between()
		if err := w.SetTrackNumber(f.survivor, "bf-"+frag, 0, i+1); err != nil {
			return partial(err)
		}
		steps++
		f.between()
		if err := w.Recompute(f.survivor); err != nil {
			return partial(err)
		}
		steps++
	}
	return nil
}

// Every write of a row ticks the run, which renews the scan stand-down it holds
// (the executor's lease is minutes, a row can write for longer), whether the
// write is a journaled book_file step or a recompute.
func TestRepairsKinds_EveryWriteRenewsTheStandDown(t *testing.T) {
	s := newMemStore()
	f := &fileGroupFixer{survivor: "sv", frags: []string{"f1", "f2", "f3", "f4"}}
	files, kt := fileGroupKit(t, s, f)
	touches, before, unrenewed := 0, 0, 0
	f.between = func() {
		if touches == before {
			unrenewed++
		}
		before = touches
	}
	require.NoError(t, kt.applyOne(t.Context(), "g", func() { touches++ }))
	require.Equal(t, 1, unrenewed, "only the first write has none before it")
	require.Equal(t, 4, files.recomputes)
	for _, id := range f.frags {
		require.Equal(t, "sv", files.rows["bf-"+id].BookID)
	}
}

// A lease found lapsed by a write's own tick stops the run, and that write is
// already refused.
func TestRepairsKinds_WriteBehindALapsedStandDownIsRefused(t *testing.T) {
	s := newMemStore()
	f := &fileGroupFixer{survivor: "sv", frags: []string{"f1", "f2"}}
	files, kt := fileGroupKit(t, s, f)
	ctx, lapse := context.WithCancelCause(t.Context())
	defer lapse(nil)
	steps := 0
	f.between = func() { steps++ }
	err := kt.applyOne(ctx, "g", func() {
		if steps == 4 { // the second fragment's move
			lapse(tasks.ErrHoldLost)
		}
	})
	require.ErrorIs(t, err, tasks.ErrFenced)
	require.Equal(t, "sv", files.rows["bf-f1"].BookID)
	require.Equal(t, "f2", files.rows["bf-f2"].BookID, "the write behind the lapse is not made")
	require.Equal(t, 1, files.recomputes)
}

// fileGroupKit is f over its books and book_file rows, planned.
func fileGroupKit(t *testing.T, s *memStore, f *fileGroupFixer) (*memFiles, *kit) {
	t.Helper()
	files := &memFiles{rows: map[string]*database.BookFile{}}
	s.add("sv", "Survivor", "/lib/A/sv/x.m4b", nil)
	for _, id := range f.frags {
		s.add(id, id, "/lib/A/"+id+"/x.m4b", nil)
		files.rows["bf-"+id] = &database.BookFile{ID: "bf-" + id, BookID: id, FilePath: "/lib/A/" + id + "/x.m4b"}
	}
	kt := newKit(t, s, f)
	kt.k.deps.NewWriter = func(context.Context, tasks.RunID, Fixer) (*Writer, error) {
		journal := &creditFake{credits: map[string][]database.BookAuthor{}}
		return NewWriter(s, s, "file-group", "bulk_update", "rp-").WithJournal(files, journal, "op-apply"), nil
	}
	kt.plan(t.Context())
	return files, kt
}

// applyOne applies row id in a Live run whose liveness ticks go to touch, and
// returns the row's error.
func (kt *kit) applyOne(ctx context.Context, id string, touch func()) error {
	kt.t.Helper()
	run := &modeRun{FakeRun: taskstest.NewFakeRun(ctx, kt.kind()), mode: tasks.ModeLive, touch: touch,
		standDown: func(tasks.Key) (tasks.Hold, error) { return &recordedHold{}, nil }}
	rc := tasks.NewRC(run)
	c, ok, err := kt.k.load(rc, nil, id)
	require.NoError(kt.t, err)
	require.True(kt.t, ok)
	var rowErr error
	_, _ = tasks.RunItems(rc, tasks.Fixed(1, "test"), []int{0}, func(ic *tasks.ItemRC, _ int) error {
		row, err := kt.k.evaluate(ic, nil, c)
		if err == nil {
			err = kt.k.apply(ic, kt.w, nil, row)
		}
		rowErr = err
		return err
	})
	return rowErr
}

// A Writer whose fence is revoked refuses Modify with the fence's error and
// never reaches ModifyBook, even with no stand-down lease installed.
func TestWriter_FencedRefusesModify(t *testing.T) {
	s := newMemStore()
	s.add("b1", "One", "/lib/A/One/one.m4b", nil)
	w := NewWriter(s, s, "t", "bulk_update", "rp-")
	w.setFence(func() error { return tasks.ErrFenced })
	called := false
	_, err := w.Modify("b1", func(*database.Book) error {
		called = true
		return nil
	})
	require.ErrorIs(t, err, tasks.ErrFenced)
	require.False(t, called, "ModifyBook ran for a fenced write")
	require.Equal(t, "One", s.title("b1"))
	require.Zero(t, w.Writes())

	// Cleared, the same Writer writes again.
	w.setFence(nil)
	_, err = w.Modify("b1", func(b *database.Book) error {
		b.Title = "Two"
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, "Two", s.title("b1"))
}

// ---- LockWaiting ----

// countingFence permits ok asks (ok < 0: every one) and counts them.
type countingFence struct {
	mu    sync.Mutex
	calls int
	ok    int
}

func (l *countingFence) ask() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	if l.ok < 0 || l.calls <= l.ok {
		return nil
	}
	return tasks.ErrFenced
}

func (l *countingFence) n() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// While an outside holder keeps the lock, the waiter asks the run's fence (which
// renews the stand-down) on its interval, and once more after acquiring.
func TestWriter_LockWaitingRenewsWhileWaiting(t *testing.T) {
	var mu sync.Mutex
	mu.Lock()
	w := NewWriter(newMemStore(), newMemStore(), "t", "bulk_update", "rp-")
	fence := &countingFence{ok: -1}
	w.setFence(fence.ask)
	w.lockRenewEvery = 5 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- w.LockWaiting(context.Background(), "test lock", mu.Lock, mu.Unlock) }()
	require.Eventually(t, func() bool { return fence.n() >= 5 }, 5*time.Second, time.Millisecond,
		"renewals while the lock is held elsewhere")
	before := fence.n()
	mu.Unlock()
	require.NoError(t, <-done)
	require.Greater(t, fence.n(), before, "renewed after acquiring")
	require.False(t, mu.TryLock(), "the waiter holds the lock")
	mu.Unlock()
}

// A run stopped while waiting returns tasks.ErrFenced without the
// lock, and the lock is released once the queued acquire gets it.
func TestWriter_LockWaitingRefusesAStoppedRun(t *testing.T) {
	var mu sync.Mutex
	mu.Lock()
	w := NewWriter(newMemStore(), newMemStore(), "t", "bulk_update", "rp-")
	fence := &countingFence{ok: 3}
	w.setFence(fence.ask)
	w.lockRenewEvery = 5 * time.Millisecond
	err := w.LockWaiting(context.Background(), "test lock", mu.Lock, mu.Unlock)
	require.ErrorIs(t, err, tasks.ErrFenced)
	require.Equal(t, 4, fence.n(), "renewed until the first refusal, then stopped")
	mu.Unlock()
	require.Eventually(t, func() bool {
		if mu.TryLock() {
			mu.Unlock()
			return true
		}
		return false
	}, 5*time.Second, time.Millisecond, "the abandoned acquire hands the lock back")
	_, err = w.Modify("x", func(*database.Book) error { return nil })
	require.ErrorIs(t, err, tasks.ErrFenced)
}

// A stopped run is refused before waiting; ctx ending stops the wait.
func TestWriter_LockWaitingStopsOnFenceOrContext(t *testing.T) {
	var mu sync.Mutex
	w := NewWriter(newMemStore(), newMemStore(), "t", "bulk_update", "rp-")
	w.setFence(func() error { return tasks.ErrFenced })
	require.ErrorIs(t, w.LockWaiting(context.Background(), "test lock", mu.Lock, mu.Unlock), tasks.ErrFenced)
	require.True(t, mu.TryLock(), "never acquired")
	// mu stays held: the next waiter blocks until ctx ends.
	w2 := NewWriter(newMemStore(), newMemStore(), "t", "bulk_update", "rp-")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, w2.LockWaiting(ctx, "test lock", mu.Lock, mu.Unlock), context.DeadlineExceeded)
	mu.Unlock()
}

// Writes implements Fixer: MoveBookFiles and SetTrackNumber (book_files, operations) and Recompute.
func (f *fileGroupFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.BookFiles, bookres.Operations}
}
