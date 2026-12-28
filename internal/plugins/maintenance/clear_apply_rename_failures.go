// file: internal/plugins/maintenance/clear_apply_rename_failures.go
// guid: 1c9f4a67-52b8-4d03-ae71-8f605d2c9b34

// Clears the metadata apply pipeline's DURABLE RENAME-FAILURE records.
//
// 🔴 WHY THIS EXISTS. The apply write-back records a durable failure for a book
// whose rename was blocked by an unresolvable path collision, and skips that
// book on later runs — that is the fix for "one bad item constantly makes it
// fail" (organizer/apply_failure.go). The record self-heals on its own when the
// blocking file changes, goes away, or the book starts targeting a different
// path, so in the normal case nothing needs to be run.
//
// This op exists for the abnormal case: a MISCLASSIFICATION. If the resolver
// ever records a failure for a reason that turns out to be wrong, the record
// must not be permanent, and an operator must not have to edit a preference
// keyspace by hand to undo it. Dry-run by default; apply=true blanks the
// records so the affected books are attempted again on the next apply.
//
// It never touches a file and never touches a book_file row.
package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/mediacore/tasks"
)

// clearApplyRenameFailureRow is one record, reported so a dry run tells the
// operator exactly what it would clear and why the book was blocked.
type clearApplyRenameFailureRow struct {
	BookID       string `json:"book_id"`
	TargetPath   string `json:"target_path"`
	OccupantPath string `json:"occupant_path"`
	Reason       string `json:"reason"`
	RecordedAt   string `json:"recorded_at"`
	Cleared      bool   `json:"cleared"`
}

type clearApplyRenameFailuresResult struct {
	Scanned int                          `json:"scanned"`
	Matched int                          `json:"matched"`
	Cleared int                          `json:"cleared"`
	Errors  int                          `json:"errors"`
	Rows    []clearApplyRenameFailureRow `json:"rows"`
}

// t6g3ClearApplyRenameFailuresKind is the native kind of
// maintenance.clear-apply-rename-failures (F5-08).
const t6g3ClearApplyRenameFailuresKind tasks.Kind = "books.maintenance.clear-apply-rename-failures"

// clearApplyRenameFailuresScope is what the body takes of the params: HEAD's
// params without Apply, which is the run's mode (env.Live) and never a param on
// the native side (05-tasks 5T.3.7 mode contract item 3).
type clearApplyRenameFailuresScope struct {
	BookIDs []string `json:"book_ids,omitempty"`
}

// clearApplyRenameFailuresEnv is what runClearApplyRenameFailuresCore needs
// from its engine: the base (Live is HEAD's apply=true).
type clearApplyRenameFailuresEnv struct{ t6g3Base }

// clearApplyRenameFailuresKind builds the native kind. HEAD declares a Preview,
// so the native kind runs in either mode. Its params are decoded from the raw
// payload so an apply key is refused rather than ignored: a caller who sends
// apply=true must not get a silent preview. Writes found:
// SetUserPreferenceForUser blanks a record in the _system preference keyspace
// (user_state); the op never touches a file or a book_file row.
func (p *Plugin) clearApplyRenameFailuresKind(deps t6g3Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	eff := tasks.Writes(t6g3Res(bookres.UserState))
	return tasks.Task(t6g3ClearApplyRenameFailuresKind, tasks.TaskSpec[json.RawMessage, clearApplyRenameFailuresResult]{
		Common: t6g3Common(t6g3ClearApplyRenameFailuresKind, sched, tasks.Common{
			ProgressTimeout: 10 * time.Minute,
			Title:           "Clear apply rename-failure records",
			Help:            "Clears the durable rename-failure records the metadata apply pipeline writes for books whose rename was blocked by an unresolvable path collision. Those records make the apply skip a known-broken book instead of re-attempting it on every run, and they clear themselves when the blocking file changes or goes away — so run this only to undo a misclassification. Dry-run by default; apply=true blanks the records. Optional book_ids scopes it. Touches no files and no book_file rows.",
			// ResumeFromZero: it blanks records and skips ones already blank, so a re-run is idempotent.
			Resume:         tasks.ResumeFromZero,
			Priority:       tasks.PriorityLow,
			ConcurrencyKey: "books.maintenance.clear-apply-rename-failures",
			Timeout:        10 * time.Minute,
			Ready:          []tasks.ReadySignal{t6g3SignalMemDB},
			Effects:        eff,
		}),
		Run: func(rc *tasks.RC, raw json.RawMessage) (clearApplyRenameFailuresResult, error) {
			var scope clearApplyRenameFailuresScope
			if err := t6g3DecodeParams(t6g3ClearApplyRenameFailuresKind, raw, &scope, t6g3ModeKeys...); err != nil {
				return clearApplyRenameFailuresResult{}, err
			}
			base, err := t6g3NativeBase(t6g3ClearApplyRenameFailuresKind, rc, deps, true)
			if err != nil {
				return clearApplyRenameFailuresResult{}, err
			}
			if err := t6g3NeedStore(t6g3ClearApplyRenameFailuresKind, base); err != nil {
				return clearApplyRenameFailuresResult{}, err
			}
			return runClearApplyRenameFailuresCore(rc.Context(), scope, clearApplyRenameFailuresEnv{base})
		},
	})
}

// runClearApplyRenameFailuresCore is the shared body of both shells. It returns
// the result instead of storing it.
func runClearApplyRenameFailuresCore(ctx context.Context, params clearApplyRenameFailuresScope, env clearApplyRenameFailuresEnv) (clearApplyRenameFailuresResult, error) {
	wanted := make(map[string]struct{}, len(params.BookIDs))
	for _, id := range params.BookIDs {
		if s := strings.TrimSpace(id); s != "" {
			wanted[s] = struct{}{}
		}
	}

	prefs, err := env.Store.GetAllPreferencesForUser("_system")
	if err != nil {
		return clearApplyRenameFailuresResult{}, fmt.Errorf("list _system preferences: %w", err)
	}
	res := clearApplyRenameFailuresResult{Scanned: len(prefs)}
	for _, pref := range prefs {
		prefix := organizer.ApplyRenameFailurePrefix
		if !strings.HasPrefix(pref.Key, prefix) {
			// Organize's in-place collision skips share the record shape under
			// their own prefix; this op is the escape hatch for both.
			prefix = organizer.OrganizeCollisionSkipPrefix
			if !strings.HasPrefix(pref.Key, prefix) {
				continue
			}
		}
		// A blank value is an ALREADY-CLEARED record, not a live one: clearing
		// writes "" rather than deleting the row (the same convention
		// ClearCheckpoints uses), so skipping it here is what keeps the
		// reported count honest.
		if strings.TrimSpace(pref.Value) == "" {
			continue
		}
		bookID := strings.TrimPrefix(pref.Key, prefix)
		if len(wanted) > 0 {
			if _, ok := wanted[bookID]; !ok {
				continue
			}
		}

		row := clearApplyRenameFailureRow{BookID: bookID}
		var rec organizer.ApplyRenameFailure
		if err := json.Unmarshal([]byte(pref.Value), &rec); err == nil {
			row.TargetPath = rec.TargetPath
			row.OccupantPath = rec.OccupantPath
			row.Reason = rec.Reason
			row.RecordedAt = rec.RecordedAt
		} else {
			// An unreadable record is still worth clearing — it is exactly the
			// kind of stuck state this op exists for.
			row.Reason = fmt.Sprintf("unreadable record: %v", err)
		}
		res.Matched++

		if env.Live {
			if err := ctx.Err(); err != nil {
				return clearApplyRenameFailuresResult{}, err
			}
			if err := env.Writer.SetUserPreferenceForUser("_system", pref.Key, ""); err != nil {
				res.Errors++
				env.Log(slog.LevelWarn, fmt.Sprintf("could not clear record for book %s: %v", bookID, err))
			} else {
				row.Cleared = true
				res.Cleared++
			}
		}
		res.Rows = append(res.Rows, row)
	}

	sort.Slice(res.Rows, func(i, j int) bool { return res.Rows[i].BookID < res.Rows[j].BookID })

	summary := fmt.Sprintf("Apply rename-failure records: %d matched, %d cleared (apply=%t)",
		res.Matched, res.Cleared, env.Live)
	env.Log(slog.LevelInfo, summary)
	env.Progress(1, 1, summary)
	return res, nil
}
