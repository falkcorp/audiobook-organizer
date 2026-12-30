// file: internal/plugins/maintenance/file_intro_reparse_head_test.go
// guid: c791267e-15b7-4ce6-901e-0f639939fa13

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"log/slog"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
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

func (p *Plugin) reparseFileIntrosDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      reparseFileIntrosID,
		Preview: previewtest.PreviewSpec{Params: reparseFileIntrosParams{}},
		Timeout: 6 * time.Hour,
		Run:     p.runReparseFileIntros,
	}
}

// headReparseReads is the op's reads over a HEAD store.
type headReparseReads struct{ OpsStore }

func (h headReparseReads) VisitBookFilesComplete(fn func(*database.BookFileCore)) error {
	return headVisitBookFiles(h.OpsStore, true, fn)
}

func (p *Plugin) runReparseFileIntros(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
	env := reparseFileIntrosEnv{reads: headReparseReads{store}, reporter: reporter}
	if w, ok := database.AsCapability[database.BookFileIntroReparser](store); ok {
		env.writer = w
	}
	res, err := runReparseFileIntros(ctx, env, dryRun)
	if serr := headops.ReporterSetResult(reporter, res); serr != nil {
		_ = reporter.Log(slog.LevelWarn, fmt.Sprintf("could not persist result data: %v", serr))
	}
	return err
}
