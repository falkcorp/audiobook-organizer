// file: internal/plugins/maintenance/ident_index.go
// guid: 90d81b9d-7102-4e21-a4ac-e55a95d3922c

package maintenance

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

// identIndexKind is rule R3: "books." + database.IdentIndexRebuildOpID.
const identIndexKind tasks.Kind = "books." + database.IdentIndexRebuildOpID

// --- ident: identification index rebuild op ---
//
// The index (ident:state:, ident:by:, the in-memory counters), its
// write-through and its boot build live in internal/books/store/ident_state.go.
// Every boot builds or reconciles it, and SuperviseIdentIndex retries a failed
// boot build with backoff; once those retries are spent it logs an ERROR
// naming this op. This op is the
// manual handle for the same rebuild: after that ERROR, or after a rollback to
// a build that predates the index (whose writes did not maintain it).
//
// Preview by default (owner rule 2026-09-25): `{}` runs VerifyIdentIndex --
// the rebuild's two passes in read-only form plus the counter drift -- and
// reports what a rebuild would change; `{"dry_run": false}` rebuilds. The
// rebuild writes ident: rows only, never book or cache rows.
//
// Liveness is manual: one progress stamp before and one after. A rebuild is a
// keys-and-small-rows pass (about 0.2 s per 5,000 books in testing), far
// inside the default progress timeout.
//
// It resolves the store method through database.AsCapability: OpsStore() can be
// a Store-embedding decorator (server.indexedStore, until 07-S3), which hides every
// *PebbleStore method outside database.Store.

type identIndexRebuilder interface {
	VerifyIdentIndex(ctx context.Context) (database.IdentIndexReport, error)
	RebuildIdentIndex(ctx context.Context) (database.IdentRebuildStats, error)
}

// identIndexEnv is what the core needs from its engine (rules R2 and R10).
type identIndexEnv struct {
	Summary func(string)
	t6g4Base
}

// t6g4IdentIndexView is the identIndexRebuilder the core hands the preview and
// rebuild passes: its verify read comes from env.Store and its rebuild write
// from env.Writer.
type t6g4IdentIndexView struct {
	t6g4IdentReads
	t6g4IdentWrites
}

// identIndexNativeParams is the native run's params: none of its own, and the
// three mode keys accepted only to be refused (HEAD took dry_run through
// opmode.DryRunParams; the native run's mode comes from the start request).
type identIndexNativeParams struct {
	t6g4ModeKeys
}

// identIndexKind is the native shell (rule R2 item 3). It refuses a dry_run
// param: the run's mode decides, preview by default as at HEAD.
func (p *Plugin) identIndexKind(deps t6g4Deps, sched *tasks.Schedule) tasks.Definition {
	return tasks.Task(identIndexKind, tasks.TaskSpec[identIndexNativeParams, struct{}]{
		Title: "Identification index rebuild",
		Help: "Manual rebuild of the book identification index (ident:state: and ident:by: rows and " +
			"their in-memory counts) that the Library's ident: filter and the review summary's ident_counts " +
			"read. Every boot already builds or reconciles it and retries a failure, so this is the manual " +
			"handle for the same repair. Preview by default: reports the books whose state is wrong, the " +
			"orphan rows and keys, and the counter drift, writes nothing. Started in live mode it rebuilds; " +
			"ident: queries answer 503 while a from-scratch rebuild runs. Writes ident: rows only, never " +
			"book or metadata cache rows.",
		// HEAD declares books; the rebuild writes ident: index rows (indexes).
		Effects: tasks.Writes(t6g4Res(bookres.Books, bookres.Indexes)...).WholeKind(reasonWholeIndexPass),
		Perms:   taskkit.Scheduled(tasks.Permissions{Start: t6g4StartRequirement(), Manage: taskmanage.Requirement()}, sched),
		// FromZero after a restart: the rebuild is idempotent (a row already correct is
		// not rewritten), and boot reconciles the index anyway.
		Resume:         tasks.ResumeFromZero,
		Priority:       tasks.PriorityLow,
		ConcurrencyKey: tasks.Key("books.maintenance.ident-index"),
		Timeout:        30 * time.Minute,
		Schedule:       sched,
		Ready:          []tasks.ReadySignal{t6g4SignalMemDB},
		Run: func(rc *tasks.RC, in identIndexNativeParams) (struct{}, error) {
			if err := t6g4RefuseModeKeys(rc.Kind(), in.t6g4ModeKeys); err != nil {
				return struct{}{}, err
			}
			base, err := t6g4NativeBase(rc, deps, true)
			if err != nil {
				return struct{}{}, err
			}
			return p.runIdentIndexRebuildCore(rc.Context(), struct{}{}, identIndexEnv{t6g4Base: base, Summary: rc.SuccessSummary})
		},
	})
}

// runIdentIndexRebuildCore is HEAD's body (rule R2 item 1) after the mode and the
// store capability were resolved: a preview verifies through env.Store, a live
// run rebuilds through env.Writer.
func (p *Plugin) runIdentIndexRebuildCore(ctx context.Context, _ struct{}, env identIndexEnv) (struct{}, error) {
	rep := env.reporter(ctx)
	if !env.Live {
		return struct{}{}, previewIdentIndex(ctx, t6g4IdentIndexView{env.Store, env.Writer}, rep, env.Summary)
	}
	return struct{}{}, rebuildIdentIndex(ctx, t6g4IdentIndexView{env.Store, env.Writer}, rep, env.Summary)
}

// previewIdentIndex is the read-only mode: it reports what a rebuild would
// change and writes nothing.
func previewIdentIndex(ctx context.Context, r identIndexRebuilder, reporter sdk.Reporter, summary func(string)) error {
	_ = reporter.UpdateProgress(0, 1, "verifying the identification index (preview, writes nothing)")
	rep, err := r.VerifyIdentIndex(ctx)
	if err != nil {
		return fmt.Errorf("verify identification index: %w", err)
	}
	msg := fmt.Sprintf("preview: ready=%t books=%d rows_wrong=%d orphan_rows=%d bad_keys=%d "+
		"counter_drift=%d undecodable=%d; run with dry_run=false to rebuild",
		rep.Ready, rep.Books, rep.RowsWrong, rep.OrphanRows, rep.BadKeys, rep.CounterDrift, rep.Undecodable)
	if rep.Clean() {
		msg = fmt.Sprintf("preview: the identification index matches its %d books (undecodable=%d); nothing to rebuild",
			rep.Books, rep.Undecodable)
	}
	_ = reporter.Log(slog.LevelInfo, msg)
	_ = reporter.UpdateProgress(1, 1, msg)
	if summary != nil {
		if rep.Clean() {
			summary(fmt.Sprintf("%d books checked, nothing to rebuild", rep.Books))
		} else {
			summary(fmt.Sprintf("%d books checked in preview, %d incorrect entries, %d orphaned entries, %d invalid keys", rep.Books, rep.RowsWrong, rep.OrphanRows, rep.BadKeys))
		}
	}
	return nil
}

func rebuildIdentIndex(ctx context.Context, r identIndexRebuilder, reporter sdk.Reporter, summary func(string)) error {
	_ = reporter.UpdateProgress(0, 1, "rebuilding the identification index")
	st, err := r.RebuildIdentIndex(ctx)
	if err != nil {
		return fmt.Errorf("rebuild identification index (scanned %d books before failing; a from-scratch "+
			"rebuild leaves the index not ready, so ident: queries answer 503 until a rebuild succeeds): %w",
			st.Books, err)
	}
	msg := fmt.Sprintf("rebuilt the identification index: books=%d rows_fixed=%d rows_removed=%d "+
		"keys_removed=%d counter_drift=%d undecodable=%d from_scratch=%t in %s",
		st.Books, st.RowsFixed, st.RowsRemoved, st.KeysRemoved, st.CounterDrift, st.Undecodable,
		st.FromScratch, st.Duration.Round(time.Millisecond))
	_ = reporter.UpdateProgress(1, 1, msg)
	if st.Undecodable > 0 {
		// Not green: those books are in no state, so the counts leave them
		// out until their rows are repaired.
		_ = reporter.Log(slog.LevelError, msg)
		return fmt.Errorf("identification index rebuilt, but %d book row(s) cannot be decoded and are "+
			"not counted in any state until they are repaired", st.Undecodable)
	}
	_ = reporter.Log(slog.LevelInfo, msg)
	if summary != nil {
		summary(fmt.Sprintf("%d books indexed, %d entries fixed, %d removed", st.Books, st.RowsFixed, st.RowsRemoved))
	}
	return nil
}
