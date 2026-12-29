// file: internal/server/pending_writeback_op_test.go
// guid: 64d260e0-2f8a-4ec0-9c23-f40796947a70

package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbtest "github.com/falkcorp/audiobook-organizer/internal/books/store/storetest"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/policy"
	"github.com/stretchr/testify/require"
)

// quietTagWriter is the parts of a pendingWriteBackWriter most tests leave
// alone: nothing held, nobody listening, nothing to wait for.
type quietTagWriter struct {
	stateMu sync.Mutex
	state   tagWriteState
}

func (q *quietTagWriter) SaveTagWriteState(_ context.Context, st tagWriteState) error {
	q.stateMu.Lock()
	defer q.stateMu.Unlock()
	st.Retries = maps.Clone(st.Retries)
	q.state = st
	return nil
}
func (q *quietTagWriter) TagWriteState() (tagWriteState, error) {
	q.stateMu.Lock()
	defer q.stateMu.Unlock()
	st := q.state
	st.Retries = maps.Clone(st.Retries)
	return st, nil
}
func (*quietTagWriter) TagWriteHolds() (map[string]bool, error)   { return map[string]bool{}, nil }
func (*quietTagWriter) Held(string) (bool, error)                 { return false, nil }
func (*quietTagWriter) StandAside(string) string                  { return "" }
func (*quietTagWriter) WriteSet(id string) []string               { return []string{id} }
func (*quietTagWriter) Playing([]string, time.Time) (bool, error) { return false, nil }

func testPendingRun() pendingRun {
	return pendingRun{Asked: true, Now: time.Now, Open: func(time.Time) bool { return true }}
}

// tagWriterRig runs the writer over books held in memory, one at a time, with a
// clock the test moves.
type tagWriterRig struct {
	quietTagWriter
	now     time.Time
	books   map[string]*database.Book
	writes  []string
	held    map[string]bool
	shares  map[string]bool // lists a file of a held book
	playing map[string]bool
	groups  map[string][]string
	aside   string
	open    bool
	limit   int
	onWrite func(ctx context.Context, id string) error
	summary string
}

func newTagWriterRig() *tagWriterRig {
	return &tagWriterRig{now: time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC), books: map[string]*database.Book{}, open: true,
		quietTagWriter: quietTagWriter{state: tagWriteState{Started: true}}}
}

// edited adds books whose last edit was ago before the clock.
func (r *tagWriterRig) edited(ago time.Duration, ids ...string) {
	for _, id := range ids {
		at := r.now.Add(-ago)
		r.books[id] = &database.Book{ID: id, MetadataUpdatedAt: &at}
	}
}

func (r *tagWriterRig) PendingBooks() ([]database.BookCore, error) {
	var out []database.BookCore
	for _, b := range r.books {
		out = append(out, b.Core())
	}
	return out, nil
}
func (r *tagWriterRig) TagWriteHolds() (map[string]bool, error) { return r.held, nil }
func (r *tagWriterRig) Held(id string) (bool, error)            { return r.held[id] || r.shares[id], nil }
func (r *tagWriterRig) StandAside(string) string                { return r.aside }
func (r *tagWriterRig) WriteSet(id string) []string             { return append([]string{id}, r.groups[id]...) }
func (r *tagWriterRig) Playing(ids []string, _ time.Time) (bool, error) {
	return slices.ContainsFunc(ids, func(id string) bool { return r.playing[id] }), nil
}
func (r *tagWriterRig) StillPending(id string) (bool, error) {
	core := r.books[id].Core()
	return pendingDirty(&core), nil
}
func (r *tagWriterRig) WritePending(ctx context.Context, id string, check func() error) error {
	if err := check(); err != nil {
		return err
	}
	r.writes = append(r.writes, id)
	mark := *r.books[id].MetadataUpdatedAt
	if r.onWrite != nil {
		if err := r.onWrite(ctx, id); err != nil {
			return err
		}
	}
	r.books[id].LastWrittenAt = &mark
	return nil
}

func (r *tagWriterRig) start(asked bool) error {
	r.summary = ""
	env := t7Env{
		Live: true, Log: func(slog.Level, string, ...slog.Attr) {}, Progress: func(int, int, string) {},
		Checkpoint: func(any) error { return nil }, Summary: func(s string) { r.summary = s },
		Items: func(ctx context.Context, n int, o t7ItemsOptions, f func(context.Context, int) error) error {
			for i := range n {
				r.now = r.now.Add(time.Minute) // past tagWriteLookEvery
				if err := f(ctx, i); err != nil {
					return err
				}
			}
			return nil
		},
	}
	stand := func(context.Context, string) (t7Hold, error) {
		return t7Hold{Check: func(context.Context) error { return nil }, Finish: func(err error) error { return err }}, nil
	}
	lock := func(_ context.Context, id string) (*database.Book, func(), error) {
		b := *r.books[id]
		return &b, func() {}, nil
	}
	return pendingCore(context.Background(), pendingCheckpoint{}, env, stand, r, lock, pendingRun{
		Asked: asked, Limit: r.limit, Now: func() time.Time { return r.now }, Open: func(time.Time) bool { return r.open },
	})
}

func TestTagWriter_WritesEverythingOnceWithNoCap(t *testing.T) {
	r := newTagWriterRig()
	for i := range 2 * tagWriteRound {
		r.edited(time.Hour+time.Duration(i)*time.Second, fmt.Sprintf("b%04d", i))
	}
	r.edited(time.Hour, "trashed", "merged")
	r.books["trashed"].MarkedForDeletion = new(true)
	r.books["merged"].MergedIntoBookID = new("b0000")
	require.NoError(t, r.start(false))
	require.Len(t, r.writes, 2*tagWriteRound)
	require.Len(t, slices.Compact(slices.Sorted(slices.Values(r.writes))), 2*tagWriteRound)
	require.Equal(t, fmt.Sprintf("b%04d", 2*tagWriteRound-1), r.writes[0], "the longest waiting book goes first")
	require.Equal(t, "400 books written", r.summary)
}

func TestTagWriter_LimitStillCapsARun(t *testing.T) {
	r := newTagWriterRig()
	r.edited(time.Hour, "a", "b", "c")
	r.limit = 2
	require.NoError(t, r.start(false))
	require.Len(t, r.writes, 2)
}

// Edits made one after another end in one write: a book is left until it was
// quiet for tagWriteSettle.
func TestTagWriter_ABookStillBeingEditedWaits(t *testing.T) {
	r := newTagWriterRig()
	r.edited(time.Minute, "a")
	require.NoError(t, r.start(false))
	require.Empty(t, r.writes)
	r.now = r.now.Add(tagWriteSettle)
	require.NoError(t, r.start(false))
	require.Equal(t, []string{"a"}, r.writes)
}

func TestTagWriter_StopsWhenTheWindowCloses(t *testing.T) {
	r := newTagWriterRig()
	r.edited(time.Hour, "a", "b", "c")
	r.onWrite = func(context.Context, string) error { r.open = false; return nil }
	require.NoError(t, r.start(false))
	require.Len(t, r.writes, 1)
	require.Contains(t, r.summary, "the maintenance window closed")
}

// A person's start goes on outside the window, over a later scheduled run too.
func TestTagWriter_AStartByAPersonGoesOnUntilDone(t *testing.T) {
	r := newTagWriterRig()
	r.edited(time.Hour, "a", "b", "c")
	r.open = false
	r.onWrite = func(context.Context, string) error { r.aside = "another job is waiting"; return nil }
	require.NoError(t, r.start(true))
	require.Len(t, r.writes, 1)
	require.True(t, r.state.UntilDone)

	r.aside, r.onWrite = "", nil
	require.NoError(t, r.start(false))
	require.Len(t, r.writes, 3)
	require.False(t, r.state.UntilDone, "nothing left")
}

// An existing library's old edits wait until a person starts the writer.
func TestTagWriter_WritesNothingBeforeAPersonStartedItOnce(t *testing.T) {
	r := newTagWriterRig()
	r.edited(time.Hour, "a")
	r.state.Started = false
	require.NoError(t, r.start(false))
	require.Empty(t, r.writes)
	require.Equal(t, "not started: "+tagWriteNeverStarted, r.summary)
	require.NoError(t, r.start(true))
	require.Equal(t, []string{"a"}, r.writes)
	r.edited(time.Hour, "b")
	require.NoError(t, r.start(false))
	require.Equal(t, []string{"a", "b"}, r.writes)
}

func TestTagWriter_StandsAside(t *testing.T) {
	r := newTagWriterRig()
	r.edited(time.Hour, "a")
	r.aside = "a library scan is on"
	require.NoError(t, r.start(false))
	require.Empty(t, r.writes)
	require.Equal(t, "not started: a library scan is on", r.summary)
}

func TestTagWriter_LeavesHeldAndPlayingBooksAlone(t *testing.T) {
	r := newTagWriterRig()
	r.edited(time.Hour, "held", "copy-of-held", "same-file", "playing", "free")
	r.held = map[string]bool{"held": true}
	r.shares = map[string]bool{"same-file": true}
	r.groups = map[string][]string{"copy-of-held": {"held"}}
	r.playing = map[string]bool{"playing": true}
	require.NoError(t, r.start(false))
	require.ElementsMatch(t, []string{"copy-of-held", "free"}, r.writes, "a tagged copy holds only itself")
	require.Equal(t, "2 books written, 1 left alone or only partly written, 1 being listened to", r.summary)
	require.Len(t, r.state.Retries, 1, "the shared file is looked at again later, not every two minutes")
}

// A write that leaves files alone answers no error. It is not counted as
// written, and the book is not tried again all day.
func TestTagWriter_UnfinishedAndFailedBooksWaitLongerEachTime(t *testing.T) {
	r := newTagWriterRig()
	r.edited(time.Hour, "shared", "broken", "good")
	mark := *r.books["shared"].MetadataUpdatedAt
	r.onWrite = func(_ context.Context, id string) error {
		switch id {
		case "broken":
			return errors.New("the file is busy")
		case "shared":
			r.books[id].LastWrittenAt = nil
			later := mark.Add(time.Nanosecond)
			r.books[id].MetadataUpdatedAt = &later
		}
		return nil
	}
	require.NoError(t, r.start(false))
	require.Equal(t, "1 books written, 1 left alone or only partly written, 1 failed", r.summary)
	require.Equal(t, 1, r.state.Retries["broken"].Tries)

	r.writes = nil
	r.now = r.now.Add(23 * time.Hour)
	require.NoError(t, r.start(false))
	require.NotContains(t, r.writes, "broken")
	r.now = r.now.Add(2 * time.Hour)
	require.NoError(t, r.start(false))
	require.Contains(t, r.writes, "broken")

	// The second wait is longer, and a new edit ends it.
	r.writes = nil
	r.now = r.now.Add(25 * time.Hour)
	require.NoError(t, r.start(false))
	require.NotContains(t, r.writes, "broken")
	r.edited(time.Hour, "broken")
	require.NoError(t, r.start(false))
	require.Contains(t, r.writes, "broken")
}

func TestTagWriter_StopsItselfWhenWritesGoWrong(t *testing.T) {
	many := func(r *tagWriterRig) {
		for i := range 3 * brakeFailuresInARow {
			r.edited(time.Hour, fmt.Sprintf("b%03d", i))
		}
	}
	for name, tc := range map[string]struct {
		file   error // reported for a file; the write itself then answers fail
		fail   error
		writes int
		why    string
	}{
		"failures in a row":  {fail: errors.New("no"), writes: brakeFailuresInARow, why: "20 books in a row failed"},
		"full disk":          {file: fmt.Errorf("copy: %w", syscall.ENOSPC), writes: 1, why: "the disk is full"},
		"audio would change": {file: fmt.Errorf("tags: %w", fileops.ErrAudioChanged), writes: brakeBadAudio, why: "would have changed the audio"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTagWriterRig()
			many(r)
			r.onWrite = func(ctx context.Context, _ string) error {
				if tc.file != nil {
					metafetch.WriteFailures(ctx)(tc.file)
				}
				return tc.fail
			}
			require.ErrorContains(t, r.start(false), tc.why)
			require.Len(t, r.writes, tc.writes)

			// Off until a day has passed, unless a person starts it.
			r.onWrite, r.writes = nil, nil
			require.NoError(t, r.start(false))
			require.Empty(t, r.writes)
			require.Contains(t, r.summary, tc.why)
			require.NoError(t, r.start(true))
			require.NotEmpty(t, r.writes)
		})
	}
}

func TestTagWriteHolds_AreTheBooksTaggedNoWriteback(t *testing.T) {
	store := dbtest.NewStore(t)
	b, err := store.CreateBook(&database.Book{Title: "Held", FilePath: "/lib/held.m4b"})
	require.NoError(t, err)
	require.NoError(t, store.AddBookTag(b.ID, policy.TagNoWriteback))
	held, err := tagWriteHolds(store)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{b.ID: true}, held)
}

func TestInMaintenanceWindow(t *testing.T) {
	day := config.MaintenanceConfig{Enabled: true, WindowStart: 1, WindowEnd: 4}
	night := config.MaintenanceConfig{Enabled: true, WindowStart: 23, WindowEnd: 2}
	for hour, want := range map[int][2]bool{0: {false, true}, 1: {true, true}, 2: {true, false}, 3: {true, false}, 4: {false, false}, 23: {false, true}} {
		require.Equal(t, want[0], inMaintenanceWindow(day, hour), "1-4 at %d", hour)
		require.Equal(t, want[1], inMaintenanceWindow(night, hour), "23-2 at %d", hour)
	}
	day.Enabled = false
	require.False(t, inMaintenanceWindow(day, 2))
}
