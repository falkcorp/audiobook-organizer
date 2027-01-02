// file: internal/server/pending_writeback_op.go
// guid: 3461c814-0e47-40ef-ba2d-84b91acff0bd

package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/policy"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/falkcorp/mediacore/tasks"
)

const pendingWriteBackID = "library.write-back-pending"

// pendingCheckpoint is a run's counts so far; what is left to write is read
// from the books' own marks, so a resumed run needs nothing else.
type pendingCheckpoint struct {
	Written    int `json:"written"`
	Failed     int `json:"failed"`
	Unfinished int `json:"unfinished"`
}

// pendingWriteBackWriter is what the writer reads and writes.
type pendingWriteBackWriter interface {
	tagWriteBooks
	tagWriteLimits
	SaveTagWriteState(context.Context, tagWriteState) error
	TagWriteState() (tagWriteState, error)
}

// tagWriteBooks is the pending books and the write of one.
type tagWriteBooks interface {
	PendingBooks() ([]database.BookCore, error)
	WritePending(context.Context, string, func() error) error
	WriteSet(id string) []string
	// StillPending reports whether book id is still behind its last edit.
	StillPending(id string) (bool, error)
}

// tagWriteLimits is what keeps the writer from a book, or from writing at all.
type tagWriteLimits interface {
	TagWriteHolds() (map[string]bool, error)
	// Held reports whether book id's files, as they are now, must be left alone.
	Held(id string) (bool, error)
	StandAside(runID string) string
	Playing(ids []string, since time.Time) (bool, error)
}

type pendingHead struct{ s *Server }

func (h pendingHead) PendingBooks() ([]database.BookCore, error) {
	store := h.s.storeForWiring()
	if store == nil || h.s.metadataFetchService == nil {
		return nil, fmt.Errorf("pending write-back requires storage and metadata service")
	}
	return store.GetAllBooksCore(0, 0)
}

func (h pendingHead) WritePending(ctx context.Context, id string, check func() error) error {
	return h.s.metadataFetchService.FinishApplyFileWorkTimed(tagger.WithoutBackup(ctx), id, "", true, true, metafetch.Unattended, check, metafetch.NewApplyPhaseTimings())
}

// pickTagWrites is up to limit books (0: all) whose files are ready to be
// written, the longest waiting first: edited since their last write, not in the
// last tagWriteSettle, not held, not in tried, and not waiting for a retry.
func pickTagWrites(books []database.BookCore, held map[string]bool, st *tagWriteState, tried map[string]bool, now time.Time, limit int) []string {
	var ready []*database.BookCore
	for i := range books {
		b := &books[i]
		if held[b.ID] || tried[b.ID] || !pendingDirty(b) || now.Sub(*b.MetadataUpdatedAt) < tagWriteSettle || st.waiting(b, now) {
			continue
		}
		ready = append(ready, b)
	}
	slices.SortFunc(ready, func(a, b *database.BookCore) int {
		return cmp.Or(a.MetadataUpdatedAt.Compare(*b.MetadataUpdatedAt), cmp.Compare(a.ID, b.ID))
	})
	if limit > 0 && len(ready) > limit {
		ready = ready[:limit]
	}
	ids := make([]string, len(ready))
	for i, b := range ready {
		ids[i] = b.ID
	}
	return ids
}

// pendingDirty reports a live book whose metadata changed after its files were
// last written.
func pendingDirty(b *database.BookCore) bool {
	if (b.MarkedForDeletion != nil && *b.MarkedForDeletion) || (b.MergedIntoBookID != nil && *b.MergedIntoBookID != "") {
		return false
	}
	return b.MetadataUpdatedAt != nil && (b.LastWrittenAt == nil || b.LastWrittenAt.Before(*b.MetadataUpdatedAt))
}

// itemBookLocker is a bookLocker taken on the item's own ctx, so the book's core
// ref lock is the item's (internal/booklock).
type itemBookLocker func(ctx context.Context, bookID string) (book *database.Book, release func(), err error)

// lockApplyBook is the itemBookLocker for a unit that applies or writes back one
// book's metadata: the book and the version-group members the apply may write
// (applyBookLockSet), re-read under the lock.
func (s *Server) lockApplyBook(ctx context.Context, id string) (*database.Book, func(), error) {
	return s.lockApplyBookWith(ctx, id)
}

// lockApplyBookWith is lockApplyBook that also holds also: books the unit
// will create, held from before they exist (the transcode's output book).
func (s *Server) lockApplyBookWith(ctx context.Context, id string, also ...string) (*database.Book, func(), error) {
	st := s.storeForWiring()
	if st == nil {
		return nil, nil, fmt.Errorf("lock book %s: no store", id)
	}
	return holdBookSet(ctx, st.GetBookByID, func(id string) []string {
		return append(s.applyBookLockSet(id), also...)
	})(id)
}

const (
	// tagWriteRound is how many books are listed at a time: edits made during a
	// long run are picked up, and a book edited again waits its turn once more.
	tagWriteRound = 200
	// tagWriteLookEvery is how often a run asks whether it must stop.
	tagWriteLookEvery = 10 * time.Second
	// tagWriteLongest ends a run well before its Timeout; the schedule goes on.
	tagWriteLongest = 20 * time.Hour
)

// tagWriteBrake stops the writer when its writes go wrong, so a full disk or a
// bug cannot run through the library.
type tagWriteBrake struct {
	mu       sync.Mutex
	inARow   int
	badAudio int
	why      string
}

const (
	brakeFailuresInARow = 20
	brakeBadAudio       = 3
)

func (b *tagWriteBrake) fileFailed(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.why != "":
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		b.why = "the disk is full"
	case errors.Is(err, syscall.EROFS), errors.Is(err, syscall.EIO):
		b.why = "the disk reports errors"
	case errors.Is(err, fileops.ErrAudioChanged):
		// The changed copy was thrown away; the book's file is as it was.
		if b.badAudio++; b.badAudio >= brakeBadAudio {
			b.why = fmt.Sprintf("%d writes would have changed the audio", b.badAudio)
		}
	}
}

func (b *tagWriteBrake) book(failed bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !failed {
		b.inARow = 0
		return
	}
	if b.inARow++; b.inARow >= brakeFailuresInARow && b.why == "" {
		b.why = fmt.Sprintf("%d books in a row failed", b.inARow)
	}
}

func (b *tagWriteBrake) reason() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.why
}

// tagWriteNeverStarted is why the writer does nothing on its own at first.
const tagWriteNeverStarted = "nobody has started it yet; tag the books to leave alone " + policy.TagNoWriteback + ", then start it once"

// pendingRun is how a run of the writer was started.
type pendingRun struct {
	// Asked: a person started it, so it goes on outside the maintenance window,
	// over later runs too, until nothing is left (tagWriteState.UntilDone).
	Asked bool
	Limit int // the most books one run writes; 0 is no limit
	Now   func() time.Time
	Open  func(time.Time) bool // tagWriteWindowOpen
}

// pendingCore writes the files of every book edited since their last write,
// until nothing is left, the maintenance window closes (Open), or it must stand
// aside. Each book is written once, however often it was edited, under its book
// lock (lock), taken before anything else of the book: the dirty check is read
// again under it, so a book written back meanwhile, or retired, is left alone,
// and only then is a file slot (writeBackFileGate) taken and the files written.
// The native kind declares PerItem(books) on this.
func pendingCore(ctx context.Context, ck pendingCheckpoint, env t7Env, stand t7StandDown, w pendingWriteBackWriter, lock itemBookLocker, run pendingRun) (retErr error) {
	state, err := w.TagWriteState()
	if err != nil {
		return err
	}
	if !env.Live {
		held, err := w.TagWriteHolds()
		if err != nil {
			return err
		}
		books, err := w.PendingBooks()
		if err != nil {
			return err
		}
		n, left := len(pickTagWrites(books, held, &state, nil, run.Now(), run.Limit)), 0
		for i := range books {
			if pendingDirty(&books[i]) {
				left++
			}
		}
		env.progress(n, n, fmt.Sprintf("Preview: would write metadata to %d books", n))
		env.summary(fmt.Sprintf("%d books would have metadata written, %d held back or not ready", n, left-n))
		return nil
	}
	if !state.Started && !run.Asked {
		env.summary("not started: " + tagWriteNeverStarted)
		return nil
	}
	if state.paused(run.Now()) && !run.Asked {
		env.summary("not started: " + state.PausedFor)
		return nil
	}
	if why := w.StandAside(env.OpID); why != "" {
		if run.Asked {
			state.Started, state.UntilDone = true, true
			if err := w.SaveTagWriteState(ctx, state); err != nil {
				return err
			}
		}
		env.summary("not started: " + why)
		return nil
	}
	// From here no scan or batch starts; do asks StandAside again before the
	// first book, for one that started since.
	hold, err := stand(ctx, pendingWriteBackID)
	if err != nil {
		return err
	}
	defer func() { retErr = hold.Finish(retErr) }()
	ctx, env = t7Rebind(ctx, env, hold)

	r := &pendingWriteRun{env: env, w: w, lock: lock, hold: hold, run: run, state: state, ck: ck, tried: map[string]bool{}, started: run.Now()}
	if run.Asked {
		r.state.Started, r.state.UntilDone, r.state.PausedUntil, r.state.PausedFor = true, true, time.Time{}, ""
	}
	return r.do(ctx)
}

type pendingWriteRun struct {
	env     t7Env
	w       pendingWriteBackWriter
	lock    itemBookLocker
	hold    t7Hold
	run     pendingRun
	started time.Time
	brake   tagWriteBrake

	mu      sync.Mutex
	state   tagWriteState
	ck      pendingCheckpoint
	tried   map[string]bool // every book this run was done with
	playing int
	looked  time.Time
	stopped string // why the run ends with books left
}

func (r *pendingWriteRun) do(ctx context.Context) error {
	if err := r.save(ctx); err != nil {
		return err
	}
	for r.stop() == "" {
		books, err := r.w.PendingBooks()
		if err != nil {
			return err
		}
		held, err := r.w.TagWriteHolds()
		if err != nil {
			return err
		}
		ready := pickTagWrites(books, held, &r.state, r.tried, r.run.Now(), 0)
		if len(ready) == 0 {
			r.state.UntilDone = false
			break
		}
		round := tagWriteRound
		if r.run.Limit > 0 {
			if round = min(round, r.run.Limit-len(r.tried)); round <= 0 {
				break
			}
		}
		if err := r.round(ctx, ready[:min(round, len(ready))], len(ready)); err != nil {
			if ctx.Err() != nil && errors.Is(context.Cause(ctx), tasks.ErrCanceled) {
				r.state.UntilDone = false // a person stopped it
			}
			return errors.Join(err, r.save(context.WithoutCancel(ctx)))
		}
	}
	why := r.brake.reason()
	if why != "" {
		r.state.PausedUntil, r.state.PausedFor, r.state.UntilDone = r.run.Now().Add(tagWritePause), why, false
	}
	if err := r.save(ctx); err != nil {
		return err
	}
	if why != "" {
		return fmt.Errorf("stopped itself after %d books because %s; it tries again in a day, or when you start it", r.ck.Written, why)
	}
	r.env.summary(pendingWriteSummary(r.ck, r.playing, r.stopped))
	return nil
}

func (r *pendingWriteRun) round(ctx context.Context, ids []string, ready int) error {
	base := len(r.tried)
	return t7ForEach(ctx, r.env, ids, t7ItemsOptions{
		Concurrency:     writeBackWorkers(),
		ItemTimeout:     tagWriteLimit,
		KeepAlive:       tagWriteLimit,
		CheckpointEvery: bulkWriteBackCheckpointEvery,
		CheckpointState: func(ctx context.Context, _ int) error { return r.save(ctx) },
		ProgressBase:    base,
		ProgressTotal:   base + ready,
		Label:           func(int, int) string { return "Writing pending audiobook metadata" },
	}, func(item context.Context, id string) error {
		if r.stop() != "" {
			return nil
		}
		if err := r.hold.Check(item); err != nil {
			return err
		}
		return r.book(ctx, item, id)
	})
}

// book writes one book. Only a run that must end returns an error.
func (r *pendingWriteRun) book(ctx, item context.Context, id string) error {
	set := r.w.WriteSet(id)
	playing, err := r.w.Playing(set, r.run.Now().Add(-tagWritePlaying))
	if err != nil {
		return err
	}
	if playing {
		r.finish(id, func() { r.playing++ })
		return nil
	}
	fresh, unlock, err := r.lock(item, id)
	if err == nil {
		if fresh == nil { // removed since it was listed
			r.finish(id, nil)
			return nil
		}
		defer unlock()
		core := fresh.Core()
		if !pendingDirty(&core) { // written back, or retired, since it was listed
			r.finish(id, nil)
			return nil
		}
		// Read again for each book: a hold set while the round runs counts, and
		// so does a tagged book that lists the same file.
		held, herr := r.w.Held(id)
		if herr != nil {
			return herr
		}
		if held {
			r.finish(id, func() {
				r.ck.Unfinished++
				r.state.unfinished(id, *fresh.MetadataUpdatedAt, r.run.Now())
			})
			return nil
		}
		var release func()
		if release, err = writeBackFileGate.acquire(item); err == nil {
			err = r.w.WritePending(metafetch.WithWriteFailures(item, r.brake.fileFailed), id, func() error { return r.hold.Check(item) })
			release()
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.brake.book(err != nil)
	if err != nil {
		r.env.Log(slog.LevelWarn, "pending write-back failed", slog.String("book_id", id), slog.String("reason", err.Error()))
		edited := r.run.Now()
		if fresh != nil && fresh.MetadataUpdatedAt != nil {
			edited = *fresh.MetadataUpdatedAt
		}
		r.finish(id, func() { r.ck.Failed++; r.state.unfinished(id, edited, r.run.Now()) })
		return nil
	}
	// The write answers no error for files it leaves alone (a file Deluge
	// shares), but it then leaves the book's mark, which is what counts.
	r.finish(id, func() {
		if left, lerr := r.w.StillPending(id); lerr != nil || left {
			r.ck.Unfinished++
			r.state.unfinished(id, *fresh.MetadataUpdatedAt, r.run.Now())
			return
		}
		r.ck.Written++
		delete(r.state.Retries, id)
	})
	return nil
}

func (r *pendingWriteRun) finish(id string, count func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tried[id] = true
	if count != nil {
		count()
	}
}

// stop is why no further book may be started, or "".
func (r *pendingWriteRun) stop() string {
	if why := r.brake.reason(); why != "" {
		return why
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.run.Now()
	if r.stopped != "" || now.Sub(r.looked) < tagWriteLookEvery {
		return r.stopped
	}
	r.looked = now
	switch {
	case !r.state.UntilDone && !r.run.Open(now):
		r.stopped = "the maintenance window closed"
	case now.Sub(r.started) > tagWriteLongest:
		r.stopped = "it ran for a day"
	default:
		r.stopped = r.w.StandAside(r.env.OpID)
	}
	return r.stopped
}

func (r *pendingWriteRun) save(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.w.SaveTagWriteState(ctx, r.state); err != nil {
		return fmt.Errorf("save the tag writer's state: %w", err)
	}
	return r.env.Checkpoint(r.ck)
}

func pendingWriteSummary(ck pendingCheckpoint, playing int, stopped string) string {
	parts := []string{fmt.Sprintf("%d books written", ck.Written)}
	add := func(n int, what string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, what))
		}
	}
	add(ck.Unfinished, "left alone or only partly written")
	add(ck.Failed, "failed")
	add(playing, "being listened to")
	out := strings.Join(parts, ", ")
	if len(parts) == 1 && ck.Written == 0 {
		out = "no pending metadata writes"
	}
	if stopped != "" {
		out += "; stopped because " + stopped
	}
	return out
}

// tagWriteStandDown keeps a library scan, and the folder batches that do most of
// its work, queued while the writer writes.
func tagWriteStandDown(rc *tasks.RC, deps t7Deps) t7StandDown {
	return t7StandDownBoth(t7NativeStandDown(rc, deps.StandDownKey), t7NativeStandDown(rc, tasks.Key(scanProcessKind)))
}

func newPendingRun(asked bool) pendingRun {
	return pendingRun{Asked: asked, Limit: config.Snapshot().PendingWriteBackLimit, Now: time.Now, Open: tagWriteWindowOpen}
}

func (s *Server) pendingWriteBackNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(pendingWriteBackID)
	c := t7Common(kind, sched, tasks.Common{
		Title:          "Write pending metadata",
		Help:           "Write changed metadata to audiobook files in the maintenance window, or at any time when tag writes are always allowed.",
		Priority:       tasks.PriorityLow,
		Timeout:        24 * time.Hour,
		Resume:         tasks.ResumeContinue,
		ConcurrencyKey: tasks.Key("books." + pendingWriteBackID),
		Perms:          t7Perms(auth.PermLibraryEditMetadata, auth.PermLibraryOrganize),
		Ready:          []tasks.ReadySignal{t7SignalMemDB},
	})
	c.Effects = t7HeldBookWrites(bookres.BookFiles, bookres.Files, bookres.Settings)
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, struct{}]{Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			if _, err := t7DecodeNative[struct{}](kind, raw); err != nil {
				return struct{}{}, err
			}
			var ck pendingCheckpoint
			if _, err := rc.Restore(&ck); err != nil {
				return struct{}{}, err
			}
			w, err := t7NewWriter(kind, deps, rc)
			if err != nil {
				return struct{}{}, err
			}
			env := t7NativeEnv(rc)
			env.Items = t7NativeItems(rc, tasks.Fixed(writeBackWorkers(), "bounded audiobook file writes"))
			return struct{}{}, pendingCore(rc.Context(), ck, env, tagWriteStandDown(rc, deps), w, s.lockApplyBook, newPendingRun(rc.Trigger() == tasks.TriggerManual))
		}})
}
