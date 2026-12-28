// file: internal/plugins/maintenance/itunes_clone_into_library_head_test.go
// guid: 817dc095-7b50-4331-8be1-e96f3dade524

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) itunesCloneIntoLibraryDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID: "itunes.clone-into-library",
		// apply, rollback and repair are three kinds of write and Run refuses
		// more than one; with none it is a dry run. A preview writes all three
		// false; a live run must name exactly one itself.
		Preview: sdk.PreviewSpec{Params: icParams{}, LiveOneOf: []string{"apply", "rollback", "repair"}},
		// Renamed 2026-09-25 (naming audit class 8): every iTunes op lives in itunes.*, whichever Go package implements it.
		FormerIDs:   []string{"maintenance.itunes-clone-into-library"},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Clone iTunes-only books into the library",
		Description: "Finds groups and ungrouped books with active iTunes files but no library file on disk. " +
			"Creates an organized version by reflink, reuses byte-identical files and clones beside conflicts. " +
			"Use the reported group_ids (including book:<id> for singletons) for both apply and rollback. " +
			"Explicit mixed books get " +
			"only the iTunes-side files cloned into that folder. DRY-RUN BY DEFAULT: apply=true needs group_ids " +
			"and refuses while library.scan runs; rollback=true with group_ids reverses a clone from its record; " +
			"repair=true with group_ids copies a missing chapter table onto an existing clone and re-runs the " +
			"primary hand-off.",
		// ResumeRequeue: apply re-plans every group from fresh rows and skips finished ones
		// (no longer held, or destinations exist); rollback and repair skip what is done.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "itunes.clone-into-library",
		Cancellable:     true,
		Timeout:         4 * time.Hour,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runITunesCloneIntoLibrary,
	}
}

func (p *Plugin) runITunesCloneIntoLibrary(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params icParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	report, err := p.itunesCloneIntoLibrary(ctx, params, libroot.Dir(), reporter)
	if report != nil {
		if serr := registry.ReporterSetResult(reporter, report); serr != nil {
			reporter.Logger().Warn("itunes-clone-into-library: report not persisted", "err", serr)
		}
	}
	return err
}

// itunesCloneIntoLibrary is the v2 shell: HEAD's nil-store check and runner,
// then the shared core.
func (p *Plugin) itunesCloneIntoLibrary(ctx context.Context, params icParams, rootDir string, reporter sdk.Reporter) (*icReport, error) {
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
