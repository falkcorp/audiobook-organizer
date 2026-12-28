// file: internal/server/batch_apply_refusal_reset_op.go
// guid: 23baacd9-d09b-44cf-a9e7-791961ada5b1
//
// metadata.batch-apply-refusals-reset forgets the structural refusals that
// metadata.batch-apply-cached remembers (batch_apply_refusal.go), so the next
// batch evaluates those books again.

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// batchApplyRefusalsResetOpID is the op that clears the apply_refusal: records.
const batchApplyRefusalsResetOpID = "metadata.batch-apply-refusals-reset"

// batchApplyRefusalsResetPage bounds the memory of one scan page and the size
// of one delete batch (the keyspace grows with the number of refused books).
const batchApplyRefusalsResetPage = 500

// batchApplyRefusalsResetStore is the store reads the reset makes: one key read
// per named book, or a paged scan of the refusal keyspace.
type batchApplyRefusalsResetStore interface {
	GetRaw(key string) ([]byte, error)
	ScanPrefixPage(prefix, after string, limit int) (pairs []database.KVPair, next string, err error)
}

// batchApplyRefusalsResetWriter is the one write the reset makes.
type batchApplyRefusalsResetWriter interface {
	DeleteRawBatch(keys []string) error
}

// lockRefusalBooks locks the books whose refusal records a live reset is
// about to delete (internal/booklock): a refusal record is per-book state that
// batch-apply-cached writes under the same lock, so the delete cannot cross a
// refusal being recorded. A dry run writes nothing and locks nothing.
func lockRefusalBooks(ctx context.Context, dryRun bool, ids []string) (func(), error) {
	if dryRun || len(ids) == 0 {
		return func() {}, nil
	}
	return booklock.Hold(ctx, ids...)
}

// resetApplyRefusalsVia is resetApplyRefusals with its reads and its one write
// handed in, so the shared core reaches them through its shell (rule R10).
// A live reset holds the books of each delete batch (the named books, or one
// scan page's) while it deletes their records, so the native kind declares
// PerItem(books).
func resetApplyRefusalsVia(ctx context.Context, kv batchApplyRefusalsResetStore, w batchApplyRefusalsResetWriter, bookIDs []string, dryRun bool) (int, error) {
	if len(bookIDs) > 0 {
		keys := make([]string, 0, len(bookIDs))
		ids := make([]string, 0, len(bookIDs))
		for _, id := range bookIDs {
			if id = strings.TrimSpace(id); id != "" {
				keys = append(keys, applyRefusalKey(id))
				ids = append(ids, id)
			}
		}
		release, err := lockRefusalBooks(ctx, dryRun, ids)
		if err != nil {
			return 0, err
		}
		defer release()
		// Count only keys that exist, so a dry run and a live run agree.
		present := keys[:0]
		for _, k := range keys {
			if raw, err := kv.GetRaw(k); err != nil {
				return 0, err
			} else if len(raw) > 0 {
				present = append(present, k)
			}
		}
		if !dryRun && len(present) > 0 {
			if err := w.DeleteRawBatch(present); err != nil {
				return 0, err
			}
		}
		return len(present), nil
	}
	n, after := 0, ""
	for {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		pairs, next, err := kv.ScanPrefixPage(applyRefusalKeyPrefix, after, batchApplyRefusalsResetPage)
		if err != nil {
			return n, err
		}
		keys := make([]string, 0, len(pairs))
		ids := make([]string, 0, len(pairs))
		for _, kvp := range pairs {
			keys = append(keys, kvp.Key)
			ids = append(ids, strings.TrimPrefix(kvp.Key, applyRefusalKeyPrefix))
		}
		if !dryRun && len(keys) > 0 {
			release, err := lockRefusalBooks(ctx, dryRun, ids)
			if err != nil {
				return n, err
			}
			err = w.DeleteRawBatch(keys)
			release()
			if err != nil {
				return n, err
			}
		}
		n += len(keys)
		if next == "" {
			return n, nil
		}
		after = next
	}
}

// batchApplyRefusalsResetEnv is what the shared core takes from its shell
// (rules R2 and R10).
type batchApplyRefusalsResetEnv struct {
	t7Env
	Store  batchApplyRefusalsResetStore
	Writer batchApplyRefusalsResetWriter
}

// batchApplyRefusalsResetCore is the body of the op after the params are
// decoded and the mode resolved (env.Live is !dryRun), shared by HEAD's shell
// and the native kind.
func batchApplyRefusalsResetCore(ctx context.Context, p batchApplyRefusalsResetNativeParams, env batchApplyRefusalsResetEnv) error {
	if env.Store == nil {
		return fmt.Errorf("%s: database not initialized", batchApplyRefusalsResetOpID)
	}
	dryRun := !env.Live
	n, err := resetApplyRefusalsVia(ctx, env.Store, env.Writer, p.BookIDs, dryRun)
	if err != nil {
		return fmt.Errorf("%s: %w", batchApplyRefusalsResetOpID, err)
	}
	verb := "forgot"
	if dryRun {
		verb = "would forget"
	}
	msg := fmt.Sprintf("%s %d remembered apply refusals", verb, n)
	env.Log(slog.LevelInfo, msg, slog.Int("count", n), slog.Bool("dry_run", dryRun))
	env.progress(1, 1, "complete: "+msg)
	if n == 0 {
		env.summary("no remembered refusals to clear")
	} else {
		env.summary(msg)
	}
	return nil
}

// batchApplyRefusalsResetNativeParams are the native kind's params: HEAD's
// without the two dry-run spellings, which the run's mode carries.
type batchApplyRefusalsResetNativeParams struct {
	// BookIDs limits the reset to these books. Empty forgets every record.
	BookIDs []string `json:"book_ids,omitempty"`
}

// headBatchApplyRefusalsResetWriter is HEAD's write: the store's own
// DeleteRawBatch, called exactly as HEAD's body called it.
type headBatchApplyRefusalsResetWriter struct{ kv database.RawKVStore }

func (w headBatchApplyRefusalsResetWriter) DeleteRawBatch(keys []string) error {
	return w.kv.DeleteRawBatch(keys)
}

// batchApplyRefusalsResetNative is the native books.metadata.batch-apply-refusals-reset
// kind. It deletes the apply_refusal: records (per-book keyed state, resource
// books), and only in Live; Preview counts them.
func (s *Server) batchApplyRefusalsResetNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(batchApplyRefusalsResetOpID)
	c := t7Common(kind, sched, tasks.Common{
		Title:    "Forget Remembered Apply Refusals",
		Help:     "Forget the structural refusals the cached-metadata batch apply remembers, so those books are evaluated again. dry_run (default) only counts them; book_ids limits the reset.",
		Priority: tasks.PriorityLow,
		Timeout:  30 * time.Minute,
		// ResumeFromZero: a delete-only pass; a re-run pages the keys that are left.
		Resume:         tasks.ResumeFromZero,
		ConcurrencyKey: tasks.Key("books." + batchApplyRefusalsResetOpID),
		Perms:          t7Perms(auth.PermLibraryEditMetadata),
		Ready:          []tasks.ReadySignal{t7SignalMemDB},
	})
	// PerItem(books): each delete batch runs under its books' lock
	// (resetApplyRefusalsVia).
	c.Effects = t7Writes(bookres.Books).PerItem(t7Res(bookres.Books)...)
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			np, err := t7DecodeNative[batchApplyRefusalsResetNativeParams](kind, raw)
			if err != nil {
				return struct{}{}, err
			}
			env := batchApplyRefusalsResetEnv{t7Env: t7NativeEnv(rc)}
			if deps.Store != nil {
				env.Store = deps.Store
			}
			// A Preview run writes nothing, so it builds no writer; a Live run
			// refuses up front when the owner left the factory unset.
			if env.Live {
				w, err := t7NewWriter(kind, deps, rc)
				if err != nil {
					return struct{}{}, err
				}
				env.Writer = w
			}
			return struct{}{}, batchApplyRefusalsResetCore(rc.Context(), np, env)
		},
	})
}
