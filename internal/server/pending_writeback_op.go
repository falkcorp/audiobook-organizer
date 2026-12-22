// file: internal/server/pending_writeback_op.go
// guid: 3461c814-0e47-40ef-ba2d-84b91acff0bd

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/mediacore/tasks"
)

const pendingWriteBackID = "library.write-back-pending"

type pendingParams struct {
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
}

// Selected distinguishes a completed checkpoint from a new nightly run.
type pendingCheckpoint struct {
	Selected  bool     `json:"selected"`
	Remaining []string `json:"remaining"`
}

type pendingWriteBackWriter interface {
	PendingBooks() ([]database.BookCore, error)
	WritePending(context.Context, string, func() error) error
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

// Intersect a restored checkpoint with current markers. A manual write between
// attempts can settle a book. Never add fresh work to a resumed night's budget.
func pendingIDs(books []database.BookCore, ck pendingCheckpoint, limit int, day int64) []string {
	if limit <= 0 {
		limit = 2000
	}
	dirty := map[string]bool{}
	for i := range books {
		if pendingDirty(&books[i]) {
			dirty[books[i].ID] = true
		}
	}
	var ids []string
	if ck.Selected {
		for _, id := range ck.Remaining {
			if dirty[id] {
				ids = append(ids, id)
				delete(dirty, id)
			}
		}
		return ids[:min(limit, len(ids))]
	}
	for id := range dirty {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if len(ids) <= limit {
		return ids
	}
	// Rotate through stable IDs so persistent failures cannot monopolize the cap.
	offset := int(day * int64(limit) % int64(len(ids)))
	end := offset + limit
	if end <= len(ids) {
		return ids[offset:end]
	}
	return append(ids[offset:], ids[:end-len(ids)]...)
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

// pendingCore writes each pending book under its book lock (lock), taken before
// anything else of the book: the dirty check is read again under it, so a book
// written back meanwhile, or retired, is left alone, and only then is a file
// slot (writeBackFileGate) taken and the files written. The native kind
// declares PerItem(books) on this.
func pendingCore(ctx context.Context, ck pendingCheckpoint, env t7Env, stand t7StandDown, w pendingWriteBackWriter, lock itemBookLocker, limit int) (retErr error) {
	if !env.Live {
		books, err := w.PendingBooks()
		if err != nil {
			return err
		}
		n := len(pendingIDs(books, ck, limit, time.Now().Unix()/86400))
		env.progress(n, n, fmt.Sprintf("Preview: would write metadata to %d books", n))
		env.summary(fmt.Sprintf("%d books would have metadata written", n))
		return nil
	}
	hold, err := stand(ctx, pendingWriteBackID)
	if err != nil {
		return err
	}
	defer func() { retErr = hold.Finish(retErr) }()
	ctx, env = t7Rebind(ctx, env, hold)
	books, err := w.PendingBooks()
	if err != nil {
		return err
	}
	ids := pendingIDs(books, ck, limit, time.Now().Unix()/86400)
	var mu sync.Mutex
	done := map[string]bool{}
	save := func(context.Context, int) error {
		mu.Lock()
		defer mu.Unlock()
		state := pendingCheckpoint{Selected: true}
		for _, id := range ids {
			if !done[id] {
				state.Remaining = append(state.Remaining, id)
			}
		}
		return env.Checkpoint(state)
	}
	if err := save(ctx, 0); err != nil {
		return err
	}
	var failed, written atomic.Int64
	err = t7ForEach(ctx, env, ids, t7ItemsOptions{
		Concurrency:     writeBackWorkers(),
		ItemTimeout:     3 * time.Minute,
		CheckpointEvery: bulkWriteBackCheckpointEvery,
		CheckpointState: save,
		Label:           func(int, int) string { return "Writing pending audiobook metadata" },
	}, func(item context.Context, id string) error {
		if err := hold.Check(item); err != nil {
			return err
		}
		fresh, unlock, err := lock(item, id)
		if err == nil {
			if fresh == nil {
				// Removed since it was listed: nothing left to write.
				mu.Lock()
				done[id] = true
				mu.Unlock()
				return nil
			}
			defer unlock()
			if core := fresh.Core(); !pendingDirty(&core) {
				// Written back (or retired) since it was listed.
				mu.Lock()
				done[id] = true
				mu.Unlock()
				return nil
			}
			var release func()
			release, err = writeBackFileGate.acquire(item)
			if err == nil {
				defer release()
				err = w.WritePending(item, id, func() error { return hold.Check(item) })
				if err == nil {
					written.Add(1)
				}
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			failed.Add(1)
			env.Log(slog.LevelWarn, "pending write-back failed", slog.String("book_id", id), slog.String("reason", err.Error()))
		}
		mu.Lock()
		done[id] = true
		mu.Unlock()
		return nil
	})
	saveErr := save(ctx, 0)
	if err != nil {
		return err
	}
	if saveErr != nil {
		return saveErr
	}
	env.progress(len(ids), len(ids), fmt.Sprintf("pending write-back: written %d, failed %d", int64(len(ids))-failed.Load(), failed.Load()))
	env.summary(pendingWritebackOpRunSummary(len(ids), int(written.Load()), int(failed.Load())))
	return nil
}

func (s *Server) pendingWriteBackDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              pendingWriteBackID,
		Plugin:          "library",
		Preview:         opsregistry.PreviewSpec{Params: pendingParams{}},
		Liveness:        opsregistry.LivenessManual,
		DisplayName:     "Write pending metadata",
		Description:     "Write changed metadata to audiobook files during maintenance.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         6 * time.Hour,
		ResumePolicy:    opsregistry.ResumeRestart,
		ConcurrencyKey:  pendingWriteBackID,
		Permissions:     []auth.Permission{auth.PermLibraryEditMetadata, auth.PermLibraryOrganize},
		Capabilities:    []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run: func(ctx context.Context, raw json.RawMessage, rep opsregistry.Reporter) error {
			var params pendingParams
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &params); err != nil {
					return err
				}
			}
			dry, err := opmode.ResolveDryRun(pendingWriteBackID, params.DryRun, params.DryRunCamel)
			if err != nil {
				return err
			}
			return pendingCore(ctx, pendingCheckpoint{}, t7HeadCheckpointing(t7HeadEnv(rep, !dry), rep), s.t7HeadMetadataStandDown(rep), pendingHead{s}, s.lockApplyBook, config.Snapshot().PendingWriteBackLimit)
		},
	}
}

func (s *Server) pendingWriteBackNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(pendingWriteBackID)
	c := t7Common(s.pendingWriteBackDef(), sched)
	c.Resume = t7Resume(opsregistry.ResumeRestart, true)
	c.Effects = t7HeldBookWrites(ops.ResBookFiles, ops.ResFiles)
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
			return struct{}{}, pendingCore(rc.Context(), ck, env, t7NativeStandDown(rc, deps.StandDownKey), w, s.lockApplyBook, config.Snapshot().PendingWriteBackLimit)
		}})
}

func pendingWritebackOpRunSummary(checked, written, failed int) string {
	if checked == 0 {
		return "no pending metadata writes"
	}
	return fmt.Sprintf("%d of %d books written, %d skipped, %d failed", written, checked, checked-written-failed, failed)
}
