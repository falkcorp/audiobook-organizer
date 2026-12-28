// file: internal/plugins/maintenance/itunes_clone_into_library_head_test.go
// guid: 817dc095-7b50-4331-8be1-e96f3dade524

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

func (p *Plugin) itunesCloneIntoLibraryDef() headops.OperationDef {
	return headops.OperationDef{
		ID: "itunes.clone-into-library",
		// apply, rollback and repair are three kinds of write and Run refuses
		// more than one; with none it is a dry run. A preview writes all three
		// false; a live run must name exactly one itself.
		Preview: previewtest.PreviewSpec{Params: icParams{}, LiveOneOf: []string{"apply", "rollback", "repair"}},
		Timeout: 4 * time.Hour,
		Run:     p.runITunesCloneIntoLibrary,
	}
}

func (p *Plugin) runITunesCloneIntoLibrary(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var params icParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	report, err := p.itunesCloneIntoLibrary(ctx, params, libroot.Dir(), reporter)
	if report != nil {
		if serr := headops.ReporterSetResult(reporter, report); serr != nil {
			reporter.Logger().Warn("itunes-clone-into-library: report not persisted", "err", serr)
		}
	}
	return err
}

// itunesCloneIntoLibrary is the v2 shell: HEAD's nil-store check and runner,
// then the shared core.
func (p *Plugin) itunesCloneIntoLibrary(ctx context.Context, params icParams, rootDir string, reporter taskkit.Reporter) (*icReport, error) {
	opsStore, vps := p.deps.OpsStore(), p.deps.VersionPrimaryStore()
	if opsStore == nil || vps == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	base := p.t6g5HeadBase(ctx, reporter, params.Apply || params.Rollback || params.Repair)
	env := itunesCloneEnv{
		t6g5Base: base, Items: t6g5HeadItems(reporter), Lease: p.t6g5HeadLease(reporter),
		RootDir: rootDir, Reads: base.Store,
		NewRunner: func(writes bool) (*icRunner, error) {
			reflink := p.reflinkFile
			if reflink == nil {
				reflink = fileops.Reflink
			}
			run := &icRunner{store: icStore{OpsStore: opsStore, ChapterReader: vps}, reads: opsStore, cloner: p.deps, reflink: reflink, removePath: base.Writer.RemoveClonePath, tags: p.deps.BookTagReader()}
			if um := p.deps.MergeUserStateStore(); um != nil {
				run.userState = um
			}
			if writes {
				cp, ok := database.AsCapability[chapterPersister](opsStore)
				if !ok {
					return nil, fmt.Errorf("itunes-clone-into-library: store cannot write chapter tables; refusing to write")
				}
				run.chapters = cp
			}
			return run, nil
		},
	}
	return itunesCloneCore(ctx, params, env)
}
