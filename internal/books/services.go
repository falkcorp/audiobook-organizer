// file: internal/books/services.go
// guid: f7e34fd7-50ee-457e-93dc-7cc281bd2716

package books

import (
	"context"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/taskkit"

	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/plugins/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/server"
)

// taskInputsFrom is bookTaskLists' inputs over a built server and the module's
// handles: what only the server holds comes from srv.TaskInputs, what core owns
// (the run store, the planned-row reader) from deps.TaskRows, and the schedule
// hook from the effective config and the server's live checks.
//
// The run-store handle is core's own-kinds-only view (module.TaskRows), never the
// wide RunStore: it reads and writes the runs of this module's registered kinds
// and refuses every other (core/kernel/module_tasks.go). It satisfies the
// maintenance package's CreditsRunStore and the repairs package's PlannedRows
// as it is, so no adapter widens it.
//
// Every field left unset is named here, with the reason, so a reader does not
// have to compare this with the plugins' input structs:
//
//   - Maintenance.Scan: HEAD's degraded caller (no scanner to stand down). A
//     native kind stands the scan down through rc.StandDown over StandDownKey.
//   - Acoustid.Candidates and Acoustid.NewEngine, and Dedup, when the server
//     has no dedup plugin (DedupEnabled false): server.TaskInputs says why.
func taskInputsFrom(deps module.Deps, srv *server.Server) (taskListInputs, error) {
	if deps.TaskRows == nil {
		return taskListInputs{}, fmt.Errorf("books: Deps.TaskRows is not bound: the kernel's tasks switch is off")
	}
	si, err := srv.TaskInputs()
	if err != nil {
		return taskListInputs{}, fmt.Errorf("books: %w", err)
	}
	srv.SetRestorePoints(deps.RestorePoints)
	si.Repairs.RestorePoints = deps.RestorePoints
	si.Repairs.RestoreThresholds = func() taskkit.Thresholds {
		d := ScheduleDeps{Config: deps.Config}
		var t taskkit.Thresholds
		d.read("modules.books.restore_points.fail_min", &t.Min)
		d.read("modules.books.restore_points.fail_ratio", &t.Ratio)
		return t
	}
	srv.SetRestorePolicy(si.Repairs.RestoreThresholds, deps.RequestRestart)
	srv.SetPendingBatchSize((ScheduleDeps{Config: deps.Config}).intAt("modules.books.scan.pending_batch_size"))
	srv.SetQueueDupes((ScheduleDeps{Config: deps.Config, Log: deps.Log}).flag("modules.books.review_queue.dupes_enabled"))
	srv.SetMCPEnabled((ScheduleDeps{Config: deps.Config, Log: deps.Log}).flag("modules.books.mcp.enabled"))
	srv.SetFeedbackTarget(feedbackTarget(deps.Config, deps.Log))
	hooks := srv.ScheduleHooks()
	in := taskListInputs{
		Schedules: NewSchedules(ScheduleDeps{
			Config:                    deps.Config,
			Log:                       deps.Log,
			HasDedupPlugin:            hooks.HasDedupPlugin,
			HasActivitySvc:            hooks.HasActivitySvc,
			HasMetadataFetchSvc:       hooks.HasMetadataFetchSvc,
			ScanPending:               srv.HasPendingScans,
			AIParseReady:              srv.OwedAIParseReady,
			IdentificationPending:     hooks.IdentificationPending,
			TagWritesAllowed:          hooks.TagWritesAllowed,
			TagWritesPending:          hooks.TagWritesPending,
			CollectionsRefreshPending: hooks.CollectionsRefreshPending,
			BootStart:                 hooks.BootStart,
			AwaitingDecision:          awaitingDecision(deps.TaskRows),
		}),
		Maintenance:  si.Maintenance,
		Held:         si.Held,
		Metafetch:    si.Metafetch,
		Deluge:       si.Deluge,
		Acoustid:     si.Acoustid,
		DedupEnabled: si.DedupEnabled,
		Dedup:        si.Dedup,
		MetaUpgrade:  si.MetaUpgrade,
		Repairs:      si.Repairs,
		ServerT7:     si.T7,
	}
	in.Deluge.RelocationConsumer = relocationConsumerListed()
	in.Maintenance.Runs = deps.TaskRows
	in.Maintenance.StandDownKey = scanStandDownKey
	in.Maintenance.ScanProcessKey = scanProcessStandDownKey
	in.Held.StandDownKey = scanStandDownKey
	in.MetaUpgrade.StandDownKey = scanStandDownKey
	in.Repairs.PlanRows = deps.TaskRows
	in.Repairs.StandDownKey = scanStandDownKey
	in.ServerT7.StandDownKey = scanStandDownKey
	return in, nil
}

// relocationConsumerListed reports whether the books manifest lists the
// relocation consumer (deluge.RelocationConsumer) in OutboxConsumers. It is the
// one predicate that decides it and that path-update's Permissions.SystemStart
// follows, so the flag exists exactly when the consumer that needs it does: the
// kernel refuses a flag with no declaration at boot, and refuses a declared
// consumer whose kind its owner's system actor cannot start. The events flip
// (F6-03) lists the consumer under relocationFollowUpOn (identity and tasks
// flip), so this is that predicate; module.go lists the consumer from the same one.
func relocationConsumerListed() bool { return relocationFollowUpOn() }

// awaitingDecision is ScheduleDeps.AwaitingDecision over the module's own run
// rows: whether a run of kind is in awaiting_decision (an interrupted ResumeAsk
// run that waits for an operator).
func awaitingDecision(rows module.TaskRows) func(tasks.Kind) (bool, error) {
	return func(kind tasks.Kind) (bool, error) {
		q := tasks.RunQuery{Kinds: []tasks.Kind{kind}, RunFilter: tasks.RunFilter{States: []tasks.RunState{tasks.StateAwaitingDecision}, Limit: 1}}
		for _, err := range rows.List(context.Background(), q) {
			if err != nil {
				return false, err
			}
			return true, nil
		}
		return false, nil
	}
}

// scanStandDownKey is the concurrency key the library scan kinds run under, and
// so the key of the scan stand-down marker: books.library.scan and
// books.library.scan-full share it (05-tasks 5T.8.2; the native kinds prefix
// HEAD's "library.scan" key with "books.").
const scanStandDownKey tasks.Key = "books.library.scan"

// scanProcessStandDownKey is the concurrency key of the scan's folder batches
// (books.library.scan-process, the server's scanProcessNative). It is not
// scanStandDownKey: a batch runs beside the full scan's walk, so a stand-down
// of the scan key leaves the batches running.
const scanProcessStandDownKey = maintenance.ScanBatchesKey
