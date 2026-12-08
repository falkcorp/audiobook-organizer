// file: internal/plugins/maintenance/file_intro_reparse_head_test.go
// version: 1.0.0
// guid: c791267e-15b7-4ce6-901e-0f639939fa13
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// reparseFileIntrosParams: dry_run omitted means PREVIEW (opmode.ResolveDryRun).
//
// There is no resume position. A restarted live run lists the library again and
// visits every selected file: a file whose stored parse is already current is read,
// found current and skipped without a write (reparseDecide), so a restart costs
// one read-only pass over the finished rows and nothing is rewritten. A stored
// position would skip files that came to sort before it between attempts (re-homed
// to another book, newly created), and the run would still report success; the
// extra read pass is what rules that out, and a keyed resume would need the same
// full pass as a closing sweep on top of the keyed one.
type reparseFileIntrosParams struct {
	opmode.DryRunParams
}

func (p *Plugin) reparseFileIntrosDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              reparseFileIntrosID,
		Preview:         sdk.PreviewSpec{Params: reparseFileIntrosParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     "Re-parse stored file intro transcripts",
		Description:     reparseFileIntrosHelp,
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  reparseFileIntrosID,
		// NO Writes declaration, for the reason on fileIntroTranscribeDef: the op
		// writes only the intro group of one row at a time (ReparseBookFileIntro,
		// under the row's lock, compare-and-swap on the stored bytes), and a
		// whole-row writer that reads under that lock cannot revert it because the
		// shared book_file merge classes keep the group (bookFileFieldClasses). The
		// scanner's batch upsert takes the same file stripes from its lookup to its
		// commit, so it cannot interleave with a write here. The start gate and the
		// wait before every chunk's writes are kept all the same: the other ops in
		// fileIntroBusyOps (import, folder auto-scan, bulk metadata apply) and the
		// batch paths that take no file stripe (moves, deletes) have not been checked
		// against this field, so the op does not run alongside them.
		Cancellable:     true,
		Isolate:         false,
		Timeout:         6 * time.Hour,
		ProgressTimeout: 10 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runReparseFileIntros,
	}
}

func (p *Plugin) runReparseFileIntros(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	var params reparseFileIntrosParams
	if len(rawParams) > 0 && string(rawParams) != "null" {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("%s: decode params: %w", reparseFileIntrosID, err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(reparseFileIntrosID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	env := reparseFileIntrosEnv{reads: store, queue: p.deps.OperationQueueStore(), reporter: reporter}
	if w, ok := database.AsCapability[database.BookFileIntroReparser](store); ok {
		env.writer = w
	}
	res, err := runReparseFileIntros(ctx, env, dryRun)
	if serr := registry.ReporterSetResult(reporter, res); serr != nil {
		_ = reporter.Log(slog.LevelWarn, fmt.Sprintf("could not persist result data: %v", serr))
	}
	return err
}
