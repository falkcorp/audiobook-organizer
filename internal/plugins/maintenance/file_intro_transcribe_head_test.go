// file: internal/plugins/maintenance/file_intro_transcribe_head_test.go
// version: 1.0.0
// guid: 4acf17f4-fbe4-4423-9ca4-fcec7c05e71f
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) fileIntroTranscribeDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              fileIntroOpID,
		Preview:         sdk.PreviewSpec{Params: fileIntroParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     "Transcribe file intros",
		Description:     "Transcribes the first 90 seconds of every present audio file, not just each book's first, and stores the result on the file's own record (keyed by the file's hash, so identical files are transcribed once and a rescan keeps the result). The server does no audio decoding: each file's path goes to the whisper worker, which reads and cuts the clip itself. A book's first file is handled first, and its result fills the book's transcript only when that is empty; an existing book transcript is never overwritten. Resumable: a file is done once its stored marker matches its hash, so a restart or a repeat run does only what is left. The run refuses to start while a library scan or a bulk metadata apply is running, and holds its writes until one has finished. dry_run defaults to true: a run that states no mode only counts the work and estimates the time. Param clear_run_id=<op id> removes what that run wrote (dry run first for the count); it returns files to untranscribed and cannot restore a transcript a forced re-run (only_missing=false) replaced.",
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  fileIntroOpID,
		// NO Writes declaration, on purpose. Gate 3b of the dispatcher holds any op
		// back while a running op declares an overlapping write-set, and this op
		// runs for days: declaring ResBooks/ResBookFiles would keep the nightly
		// acoustid.backfill (and every other op that declares them) queued for the
		// whole run. The gate exists to stop whole-row read-modify-write ops from
		// interleaving, and neither side of that applies here: this op writes only
		// the intro group of one row (SetBookFileIntro, under the row's lock) and
		// fills a book through ModifyBook (under the book's lock), and a whole-row
		// writer that reads under the lock cannot revert the intro group because
		// the shared book_file merge classes keep it (bookFileFieldClasses). It
		// still writes, so it declares the write capabilities, which is what makes
		// v3 treat it as a writer.
		// TWO things this does not cover. (1) The scanner's batch upsert reads the
		// stored row WITHOUT the per-file lock, so a scan can overwrite a result
		// committed between its read and its commit; that is why the op refuses to
		// start while a scan runs and re-checks before every write batch
		// (fileIntroWaitWhileBusy), a gate that narrows the window rather than
		// closing it. (2) A whole-row book writer can lose a book fill that
		// landed between its read and its write; the file result survives and a
		// forced run or clear_run_id puts that right.
		Cancellable:     true,
		Isolate:         false,
		Timeout:         30 * 24 * time.Hour,
		ProgressTimeout: 30 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite, sdk.CapFilesRead},
		Run:             p.runFileIntroTranscribe,
	}
}

// runFileIntroTranscribe is the v2 shell around runFileIntroTranscribeCore (rule R2 item 2).
func (p *Plugin) runFileIntroTranscribe(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	var params fileIntroParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("%s: decode params: %w", fileIntroOpID, err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(fileIntroOpID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	_, err = p.runFileIntroTranscribeCore(ctx, params, fileIntroEnv{
		t6g4Base: t6g4HeadBase(reporter, !dryRun, headT6G4Store{OpsStore: store, deps: p.deps}, headT6G4Writer{store: store}).withStats(headT6G4Stats{store: store}),
	})
	return err
}
