// file: internal/books/metaupgrade/metaupgrade.go
// guid: a9b8c7d6-e5f4-3210-fedc-ba9876543210

// Package metaupgrade is the books.scheduler.metadata-upgrade task: it replaces
// metadata from lower-ranked sources with a higher-ranked source's when that
// source's match passes the bulk-apply gate. The sweep itself is
// metabatch.MetadataUpgradeService; this package is the kind over it.
package metaupgrade

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// Kind is the metadata upgrade's task kind.
const Kind tasks.Kind = "books.scheduler.metadata-upgrade"

// Upgrader is the upgrade sweep: metabatch.MetadataUpgradeService.
type Upgrader interface {
	RunUpgrade(ctx context.Context, limit int, progress operations.ProgressReporter) (*metabatch.UpgradeResult, error)
}

// Inputs is everything BooksTaskLists builds the kind from.
type Inputs struct {
	// Upgrader is the sweep. Required: a server with no metadata fetch service
	// passes one that refuses.
	Upgrader Upgrader
	// StandDownKey is the concurrency key the library scan kinds run under, which
	// a run holds with rc.StandDown. Required.
	StandDownKey tasks.Key
	// Schedules is books' schedule hook.
	Schedules func(tasks.Kind) *tasks.Schedule
}

// upgradeWrites is what the sweep writes. Its one write call is
// metabatch.MetadataUpgradeService.applyOne ->
// Fetcher.ApplyMetadataCandidateWithOptions, which with BookRowOnly unset runs
// the whole apply in metafetch (service_apply.go):
//   - books: ModifyBook (service_apply.go:448, :545, :1224) and its change
//     record (RecordMetadataChange, apply_history.go:169); ModifyBook's row also
//     carries metadata_cache and the ident rows (indexes), the shared table's
//     bookW (internal/maintenance/resources/resources.go);
//   - authors: ModifyBookAuthors (service_apply.go:293), SetBookAuthors
//     (service_apply.go:551);
//   - series: CreateSeries (service_apply.go:233);
//   - field_states: persistFetchedMetadata (service_apply.go:1095) ->
//     updateFetchedMetadataState (helpers.go:767) -> WithStateSnapshot ->
//     UpsertMetadataFieldState (state_snapshot.go:110);
//   - book_files: generateSegmentTitles (service_apply.go:1098) ->
//     PatchBookFileFields (service_writeback.go:58);
//   - operations: the sweep cursor, SaveMetadataUpgradeCursor (metabatch/upgrade.go).
//   - provider_answers: the search (tryUpgradeBook -> SearchMetadataForBook -> the
//     provider fan-out) fills the shared pcache:q: and pcache:asin: rows.
//
// It is the one source of both the kind's Effects and the gated row of its write,
// so the two cannot drift.
var upgradeWrites = []bookres.Resource{
	bookres.Books, bookres.Authors, bookres.Series, bookres.BookFiles, bookres.MetadataCache,
	bookres.FieldStates, bookres.Indexes, bookres.Operations, bookres.ProviderAnswers,
}

func upgradeRows() writer.Rows {
	return writer.Rows{"RunUpgrade": resources.Union(upgradeWrites)}
}

func refs(rs ...bookres.Resource) []entity.Ref {
	out := make([]entity.Ref, 0, len(rs))
	for _, r := range rs {
		out = append(out, tasks.Res("books", string(r)))
	}
	return out
}

// BooksTaskLists returns the kind with its schedule, over the books module's own
// dependency values.
func BooksTaskLists(in Inputs) ([]tasks.Definition, error) {
	var missing []string
	for _, c := range []struct {
		name string
		set  bool
	}{
		{"Schedules", in.Schedules != nil}, {"StandDownKey", in.StandDownKey != ""}, {"Upgrader", in.Upgrader != nil},
	} {
		if !c.set {
			missing = append(missing, c.name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("metaupgrade: BooksTaskLists: missing input(s): %v", missing)
	}
	return []tasks.Definition{definition(in)}, nil
}

func definition(in Inputs) tasks.Definition {
	c := tasks.Common{
		Title: "Metadata Upgrade",
		Help:  "Replace metadata from lower-ranked sources (Open Library, Google Books, Wikipedia) with a higher-ranked source's (Hardcover, Audible) when its match passes the bulk-apply gate. User-locked fields are kept.",
		// PerItem(books, indexes, metadata_cache): each apply runs under its
		// book's lock (the book and its version group;
		// metabatch.MetadataUpgradeService.tryUpgradeBook), the book's ident:
		// rows ride in that write's batch, and the search that writes the book's
		// answer-cache pointer row runs under the book's own lock, so the sweep
		// waits only for the book it is about to write, and a scan batch only for
		// the books both touch. provider_answers is shared by design.
		Effects: tasks.Writes(refs(upgradeWrites...)...).PerItem(refs(bookres.Books, bookres.Indexes, bookres.MetadataCache)...),
		// Starting it asks for what managing a run does: settings.manage's scopes.
		Perms: tasks.Permissions{Start: taskmanage.Requirement(), Manage: taskmanage.Requirement()},
		// From zero: an upgraded book is no longer eligible and the sweep persists
		// its own cursor, so a re-run after a restart just continues the sweep.
		Resume:         tasks.ResumeFromZero,
		ConcurrencyKey: tasks.Key(Kind),
		Priority:       tasks.PriorityLow,
		Timeout:        8 * time.Hour,
		Ready:          []tasks.ReadySignal{"books.memdb"},
	}
	taskkit.SetSchedule(&c, Kind, in.Schedules)
	return tasks.Task(Kind, tasks.TaskSpec[json.RawMessage, metabatch.UpgradeResult]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (metabatch.UpgradeResult, error) {
			if rc.Mode() != tasks.ModeLive {
				return metabatch.UpgradeResult{}, fmt.Errorf("%s: preview not supported; start with mode live", Kind)
			}
			if err := refuseModeKeys(raw); err != nil {
				return metabatch.UpgradeResult{}, err
			}
			return run(rc, in)
		},
	})
}

// refuseModeKeys checks the params of a kind that takes none: they must be empty,
// null or a JSON object, and may not carry a mode key (case-insensitively, as
// encoding/json matches field names), because the mode is the start request's.
func refuseModeKeys(raw json.RawMessage) error {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return nil
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(t, &keys); err != nil {
		return fmt.Errorf("%s: decode params: %w", Kind, err)
	}
	for key := range keys {
		if strings.EqualFold(key, "dry_run") || strings.EqualFold(key, "dryRun") {
			return fmt.Errorf("%s: params carry %q; the run's mode comes from the start request, not params", Kind, key)
		}
	}
	return nil
}

// run is the sweep under the library scan's stand-down, taken before the first
// write: metadata is never applied during a library scan. A running scan does not
// refuse the run: the acquire quiesces it and waits for it to park (bounded by the
// lease), and the run fails only if it never parks. When the lease lapses the
// executor cancels the run's context with cause tasks.ErrHoldLost and the run's
// writer refuses its next write.
//
// The sweep writes through its own store, not a tasks.Writer, so the gate stamps
// it as ONE write over upgradeWrites and does not fence its individual rows.
func run(rc *tasks.RC, in Inputs) (metabatch.UpgradeResult, error) {
	hold, err := rc.StandDown(in.StandDownKey)
	if err != nil {
		return metabatch.UpgradeResult{}, fmt.Errorf("metadata upgrade: the library scan did not stand down: %w", err)
	}
	defer hold.Release()

	progress := runReporter{rc}
	p := taskkit.NewProgress(progress, 0)
	p.Start("Scanning for books with upgradeable metadata sources...")
	ctx := rc.Context()
	rc.Log().InfoContext(ctx, "Scanning for books with upgradeable metadata sources...")
	res, err := writer.Value(ctx, writer.ForRun(rc.Writer(), upgradeRows()), "RunUpgrade", writer.Ref(string(bookres.Books), ""),
		func() (*metabatch.UpgradeResult, error) {
			// 0: the sweep bounds itself by the configured bulk-apply cap.
			return in.Upgrader.RunUpgrade(ctx, 0, progress)
		})
	if err != nil {
		return metabatch.UpgradeResult{}, err
	}
	msg := fmt.Sprintf("Metadata upgrade complete: checked %d, upgraded %d, skipped %d, "+
		"owner-manual-only %d (Doctor Who / Big Finish / Torchwood), errors %d; sweep after %q -> %q (wrapped %v)",
		res.Checked, res.Upgraded, res.Skipped, res.OwnerManualOnly, res.Errors,
		res.CursorStart, res.CursorEnd, res.Wrapped)
	rc.Log().InfoContext(ctx, msg)
	p.Done(msg)
	return *res, nil
}

// runReporter is the operations.ProgressReporter the sweep takes, over the run.
type runReporter struct{ rc *tasks.RC }

func (r runReporter) UpdateProgress(current, total int, message string) error {
	t := tasks.Unknown()
	if total > 0 {
		t = tasks.Known(int64(total))
	}
	r.rc.Progress().Update(int64(current), t, message)
	return nil
}

func (r runReporter) Log(level, message string, details *string) error {
	l := slog.LevelInfo
	switch level {
	case "warn", "warning":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	case "debug":
		l = slog.LevelDebug
	}
	var attrs []slog.Attr
	if details != nil {
		attrs = append(attrs, slog.String("details", *details))
	}
	r.rc.Log().LogAttrs(r.rc.Context(), l, message, attrs...)
	return nil
}

func (r runReporter) IsCanceled() bool { return r.rc.Canceled() }
