// file: internal/plugins/maintenance/ai_journal_prune.go
// version: 1.2.4
// guid: d906856e-dcfc-4b03-a4ad-ca561f540095
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/ai/resultjournal"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/mediacore/tasks"
)

// PruneAIJournalDefID is the def the ai_journal_prune scheduler task enqueues.
const PruneAIJournalDefID = "maintenance.prune-ai-journal"

// PruneAIJournalParams optionally overrides the configured retention for one
// run. Omitted (the scheduler passes nil) means ai_journal_retention_days.
type PruneAIJournalParams struct {
	RetentionDays *int `json:"retention_days,omitempty"`
}

// PruneAIJournalResult is the op's persisted result.
type PruneAIJournalResult struct {
	RetentionDays int  `json:"retention_days"`
	Deleted       int  `json:"deleted"`
	Skipped       bool `json:"skipped"` // retention 0: keep forever, nothing scanned
}

// pruneAIJournalKind is rule R3's kind for the def above.
const pruneAIJournalKind = tasks.Kind("books." + PruneAIJournalDefID)

// pruneAIJournalWriter is the one write the op makes: pruning one journal kind.
type pruneAIJournalWriter interface {
	// AIJournalPruner opens the journal of one kind. A construction error is
	// distinct from a prune error: the op stops on the first and carries on past
	// the second.
	AIJournalPruner(kind string) (t6g1JournalPruner, error)
}

// t6g1JournalPruner is resultjournal.Journal's Prune.
type t6g1JournalPruner interface {
	Prune(ctx context.Context, maxAge time.Duration) (int, error)
}

// pruneAIJournalEnv is what the core takes from its shell.
type pruneAIJournalEnv struct {
	t6g1Env
	// DefaultDays is ai_journal_retention_days, the retention when the params
	// carry none.
	DefaultDays int
	Writer      pruneAIJournalWriter
	// StoreResult persists the run's result. HEAD's shell sets it on the
	// Reporter, and the core calls it before the final progress and log line, as
	// HEAD did. Nil on the native shell, whose result is the return value.
	StoreResult func(PruneAIJournalResult) error
}

// store persists res through StoreResult, if the shell has one.
func (e pruneAIJournalEnv) store(res PruneAIJournalResult) error {
	if e.StoreResult == nil {
		return nil
	}
	return e.StoreResult(res)
}

// pruneAIJournalCore is the body of runPruneAIJournal. The result is nil when
// the run set none (a validation failure or a construction error); it is set
// before a prune error is returned, as at HEAD.
func pruneAIJournalCore(ctx context.Context, params PruneAIJournalParams, env pruneAIJournalEnv) (*PruneAIJournalResult, error) {
	days := env.DefaultDays
	if params.RetentionDays != nil {
		days = *params.RetentionDays
	}
	if days < 0 || days > config.MaxAIJournalRetentionDays {
		return nil, fmt.Errorf("prune-ai-journal: retention_days must be between 0 and %d, got %d",
			config.MaxAIJournalRetentionDays, days)
	}
	if days == 0 {
		env.Log(slog.LevelInfo, "AI journal retention is 0 (keep forever); nothing pruned")
		res := PruneAIJournalResult{Skipped: true}
		return &res, env.store(res)
	}

	// EVERY kind, not just whisper's. This walked one hardcoded kind while
	// whisper was the only one; a second kind (llm.filename_parse) would then
	// have grown forever -- one entry per distinct filename in the library --
	// with nothing reporting a problem. resultjournal.AllKinds() is the list,
	// so a kind added there is pruned by construction.
	kinds := resultjournal.AllKinds()
	deleted := 0
	var firstErr error
	for i, kind := range kinds {
		j, err := env.Writer.AIJournalPruner(kind)
		if err != nil {
			return nil, fmt.Errorf("prune-ai-journal: %s: %w", kind, err)
		}
		env.Progress(i, len(kinds),
			fmt.Sprintf("Pruning %s journal entries older than %d day(s)", kind, days))
		n, perr := j.Prune(ctx, time.Duration(days)*24*time.Hour)
		deleted += n
		if perr != nil {
			// Keep going: one unprunable kind must not leave the others
			// unpruned. The first error is returned once every kind has been
			// attempted, with the count actually deleted.
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", kind, perr)
			}
		}
	}
	res := &PruneAIJournalResult{RetentionDays: days, Deleted: deleted}
	setErr := env.store(*res)
	if firstErr != nil {
		return res, fmt.Errorf("prune-ai-journal: deleted %d before failing: %w", deleted, firstErr)
	}
	msg := fmt.Sprintf("Pruned %d AI journal entr(ies) across %d kind(s) older than %d day(s)", deleted, len(kinds), days)
	env.Progress(len(kinds), len(kinds), msg)
	env.Log(slog.LevelInfo, msg)
	if setErr != nil {
		return res, fmt.Errorf("prune-ai-journal: persist result: %w", setErr)
	}
	return res, nil
}

// pruneAIJournalNativeParams are the native kind's params: HEAD's. The op has no
// Preview, so a mode key in params (dry_run, dryRun, apply) can only mean a
// caller who believes the run is a dry run; it is refused, not dropped
// (t6g1RefuseModeKeys).
type pruneAIJournalNativeParams struct {
	RetentionDays *int `json:"retention_days,omitempty"`
}

// UnmarshalJSON refuses the keys the run's mode replaces.
func (p *pruneAIJournalNativeParams) UnmarshalJSON(b []byte) error {
	if err := t6g1RefuseModeKeys(b); err != nil {
		return err
	}
	type plain pruneAIJournalNativeParams
	return json.Unmarshal(b, (*plain)(p))
}

// pruneAIJournalNative is the native kind. The op writes the journal and
// nothing else, and HEAD declared no Preview, so a Preview run is refused.
func (p *Plugin) pruneAIJournalNative(deps t6g1Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t6g1Common(pruneAIJournalKind, sched)
	c.Title = "Prune AI result journal"
	c.Help = "Deletes journalled whisper transcription results older than ai_journal_retention_days (default 30; 0 keeps them forever). Transcripts on books are not touched."
	c.Effects = tasks.Writes(tasks.Res("books", string(ops.ResAIJournal)))
	// FromZero after a restart: a time-based delete is idempotent; a re-run deletes
	// whatever is still past the retention window.
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = tasks.Key("books." + PruneAIJournalDefID)
	c.Timeout = time.Hour
	c.ProgressTimeout = time.Hour
	return tasks.Task(pruneAIJournalKind, tasks.TaskSpec[pruneAIJournalNativeParams, PruneAIJournalResult]{
		Common: c,
		Run: func(rc *tasks.RC, np pruneAIJournalNativeParams) (PruneAIJournalResult, error) {
			if rc.Mode() != tasks.ModeLive {
				return PruneAIJournalResult{}, fmt.Errorf("%s: preview not supported; start with mode live", pruneAIJournalKind)
			}
			if deps.AIJournalRetentionDays == nil {
				return PruneAIJournalResult{}, fmt.Errorf("%s: AIJournalRetentionDays is not wired", pruneAIJournalKind)
			}
			writer, err := t6g1WriterOf(deps, rc, pruneAIJournalKind, func(ws t6g1Writers) pruneAIJournalWriter { return ws.PruneAIJournal })
			if err != nil {
				var zero PruneAIJournalResult
				return zero, err
			}
			env := pruneAIJournalEnv{
				t6g1Env:     t6g1NativeEnv(rc),
				DefaultDays: deps.AIJournalRetentionDays(),
				Writer:      writer,
			}
			res, err := pruneAIJournalCore(rc.Context(), PruneAIJournalParams(np), env)
			if res == nil {
				res = &PruneAIJournalResult{}
			}
			return *res, err
		},
	})
}
