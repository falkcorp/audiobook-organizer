// file: internal/plugins/maintenance/backfill_head_test.go
// guid: a63dd4e9-e22f-4172-a23d-718fbf2f7b3d

package maintenance

import (
	"context"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// quietReporter drops RunItems' own progress and current-item calls. The walk
// reports its own absolute (processed, total, message) through the progress
// callback; letting RunItems report the position within the pool's index list
// as well would make the bar jump between two numberings.
type quietReporter struct{ taskkit.Reporter }

func (quietReporter) UpdateProgress(int, int, string) error { return nil }
func (quietReporter) SetCurrentItem(string)                 {}

// newYieldDue returns the YieldDue of one attempt. It is called once per
// checkpoint, serialized. The first call only starts the clock: the time to
// collect the candidates is not a checkpoint gap.
func newYieldDue(ctx context.Context, margin time.Duration) func() bool {
	return adaptiveYieldDue(ctx.Deadline, time.Now, margin, nil)
}

func (p *Plugin) externalIDBackfillDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.external-id-backfill",
		Timeout: 30 * time.Minute,
		Run:     p.runExternalIDBackfill,
	}
}

func (p *Plugin) runExternalIDBackfill(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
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
func (p *Plugin) t6g2HeadBootEnv(reporter taskkit.Reporter, workers int) t6g2Env {
	env := headT6G2Env(p, reporter)
	env.Checkpoint = reporter.Checkpoint
	env.Items = headT6G2Items(quietReporter{reporter}, workers)
	env.Writer = headT6G2Writer{deps: p.deps}
	return env
}

func (p *Plugin) movementAtomCleanupDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.movement-atom-cleanup",
		Timeout: 60 * time.Minute,
		Run:     p.runMovementAtomCleanup,
	}
}

func (p *Plugin) runMovementAtomCleanup(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	params, err := decodeBootBackfillParams("movement-atom-cleanup", raw)
	if err != nil {
		return err
	}
	_, err = runMovementAtomCleanupCore(ctx, params, p.t6g2HeadBootEnv(reporter, bootWalkWorkers))
	return err
}

func (p *Plugin) malformedM4BRemuxDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.malformed-m4b-remux",
		Timeout: 120 * time.Minute,
		Run:     p.runMalformedM4BRemux,
	}
}

func (p *Plugin) runMalformedM4BRemux(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	params, err := decodeBootBackfillParams("malformed-m4b-remux", raw)
	if err != nil {
		return err
	}
	_, err = runMalformedM4BRemuxCore(ctx, params, p.t6g2HeadBootEnv(reporter, bootWalkWorkers))
	return err
}

func (p *Plugin) malformedM4BTranscodeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.malformed-m4b-transcode",
		Timeout: 6 * time.Hour,
		Run:     p.runMalformedM4BTranscode,
	}
}

// runMalformedM4BTranscode transcodes, then, with {"quarantine_after": true}
// (boot passes it), quarantines the files the transcode could not fix: the two
// steps the old boot goroutine ran in sequence. As there, the quarantine runs
// even when the transcode failed, since it acts on files earlier transcode
// runs marked; both errors are returned.
func (p *Plugin) runMalformedM4BTranscode(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	params, err := decodeBootBackfillParams("malformed-m4b-transcode", raw)
	if err != nil {
		return err
	}
	_, err = runMalformedM4BTranscodeCore(ctx, params, p.t6g2HeadBootEnv(reporter, bootTranscodeWorkers))
	return err
}
