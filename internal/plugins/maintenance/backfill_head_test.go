// file: internal/plugins/maintenance/backfill_head_test.go
// version: 1.0.0
// guid: a63dd4e9-e22f-4172-a23d-718fbf2f7b3d
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// quietReporter drops RunItems' own progress and current-item calls. The walk
// reports its own absolute (processed, total, message) through the progress
// callback; letting RunItems report the position within the pool's index list
// as well would make the bar jump between two numberings.
type quietReporter struct{ sdk.Reporter }

func (quietReporter) UpdateProgress(int, int, string) error { return nil }
func (quietReporter) SetCurrentItem(string)                 {}

// newYieldDue returns the YieldDue of one attempt. It is called once per
// checkpoint, serialized. The first call only starts the clock: the time to
// collect the candidates is not a checkpoint gap.
func newYieldDue(ctx context.Context, margin time.Duration) func() bool {
	return adaptiveYieldDue(ctx.Deadline, time.Now, margin, nil)
}

func (p *Plugin) externalIDBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.external-id-backfill",
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     t6g2ExternalIDBackfillTitle,
		Description:     t6g2ExternalIDBackfillHelp,
		ResumePolicy:    sdk.ResumeRestart, // 04-P6: checkpoints a book-ID cursor / XML track index and yields near its deadline
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.external-id-backfill",
		Cancellable:     true, // honours ctx at every book/file; a cancelled run leaves its done flag unset
		Isolate:         false,
		Timeout:         30 * time.Minute,
		Schedule:        nil,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runExternalIDBackfill,
	}
}

func (p *Plugin) runExternalIDBackfill(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	params, err := decodeBootBackfillParams("external-id-backfill", raw)
	if err != nil {
		return err
	}
	_, err = runExternalIDBackfillCore(ctx, params, p.t6g2HeadBootEnv(reporter, t6g2BootExternalIDWorkers))
	return err
}

// t6g2HeadBootEnv is the env of a boot op under HEAD's shell: the walk's pool is
// quiet (the walk reports its own absolute progress) with the op's worker
// count, and the writer is the plugin's ServerDeps.
func (p *Plugin) t6g2HeadBootEnv(reporter sdk.Reporter, workers int) t6g2Env {
	env := headT6G2Env(p, reporter)
	env.Checkpoint = reporter.Checkpoint
	env.Items = headT6G2Items(quietReporter{reporter}, workers)
	env.Writer = headT6G2Writer{deps: p.deps}
	return env
}

func (p *Plugin) movementAtomCleanupDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.movement-atom-cleanup",
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     t6g2MovementAtomCleanupTitle,
		Description:     t6g2MovementAtomCleanupHelp,
		ResumePolicy:    sdk.ResumeRestart, // 04-P6: checkpoints a file-path cursor and yields near its deadline
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.movement-atom-cleanup",
		Cancellable:     true,  // honours ctx at every book/file; a cancelled run leaves its done flag unset
		Isolate:         false, // DISABLED 2026-05-29: PR #1172 child-mode wire-up cannot work because Pebble is single-writer; child re-open fails. See MAYDEPLOY-A revisit.
		Timeout:         60 * time.Minute,
		Schedule:        nil,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapFilesRead, sdk.CapFilesWrite, sdk.CapSubprocessSpawn},
		Run:             p.runMovementAtomCleanup,
	}
}

func (p *Plugin) runMovementAtomCleanup(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	params, err := decodeBootBackfillParams("movement-atom-cleanup", raw)
	if err != nil {
		return err
	}
	_, err = runMovementAtomCleanupCore(ctx, params, p.t6g2HeadBootEnv(reporter, bootWalkWorkers))
	return err
}

func (p *Plugin) malformedM4BRemuxDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.malformed-m4b-remux",
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     t6g2MalformedM4BRemuxTitle,
		Description:     t6g2MalformedM4BRemuxHelp,
		ResumePolicy:    sdk.ResumeRestart, // 04-P6: checkpoints a file-path cursor and yields near its deadline
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.malformed-m4b-remux",
		Cancellable:     true,  // honours ctx at every book/file; a cancelled run leaves its done flag unset
		Isolate:         false, // DISABLED 2026-05-29: PR #1172 child-mode wire-up cannot work because Pebble is single-writer; child re-open fails. See MAYDEPLOY-A revisit.
		Timeout:         120 * time.Minute,
		Schedule:        nil,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapFilesRead, sdk.CapFilesWrite, sdk.CapSubprocessSpawn},
		Run:             p.runMalformedM4BRemux,
	}
}

func (p *Plugin) runMalformedM4BRemux(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	params, err := decodeBootBackfillParams("malformed-m4b-remux", raw)
	if err != nil {
		return err
	}
	_, err = runMalformedM4BRemuxCore(ctx, params, p.t6g2HeadBootEnv(reporter, bootWalkWorkers))
	return err
}

func (p *Plugin) malformedM4BTranscodeDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.malformed-m4b-transcode",
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     t6g2MalformedM4BTranscodeTitle,
		Description:     t6g2MalformedM4BTranscodeHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.malformed-m4b-transcode",
		Cancellable:     true,
		Isolate:         false, // DISABLED 2026-05-29: PR #1172 child-mode wire-up cannot work because Pebble is single-writer; child re-open fails. See MAYDEPLOY-A revisit.
		Timeout:         6 * time.Hour,
		// C2: a full AAC re-encode can take minutes per file, so the every-25
		// -files progress cadence can leave a long gap between UpdateProgress
		// stamps. The registry watchdog's default ProgressTimeout is 5 minutes
		// (see internal/operations/registry/watchdog.go) — without an explicit
		// override here a slow but healthy transcode run risks being killed as
		// "stuck". 30m matches the precedent in intro_transcribe.go for a
		// similarly slow per-item op.
		ProgressTimeout: 30 * time.Minute,
		Schedule:        nil,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapFilesRead, sdk.CapFilesWrite, sdk.CapSubprocessSpawn},
		Run:             p.runMalformedM4BTranscode,
	}
}

// runMalformedM4BTranscode transcodes, then, with {"quarantine_after": true}
// (boot passes it), quarantines the files the transcode could not fix: the two
// steps the old boot goroutine ran in sequence. As there, the quarantine runs
// even when the transcode failed, since it acts on files earlier transcode
// runs marked; both errors are returned.
func (p *Plugin) runMalformedM4BTranscode(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	params, err := decodeBootBackfillParams("malformed-m4b-transcode", raw)
	if err != nil {
		return err
	}
	_, err = runMalformedM4BTranscodeCore(ctx, params, p.t6g2HeadBootEnv(reporter, bootTranscodeWorkers))
	return err
}
