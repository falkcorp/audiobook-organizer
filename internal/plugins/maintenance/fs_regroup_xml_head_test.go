// file: internal/plugins/maintenance/fs_regroup_xml_head_test.go
// guid: 659df362-5214-4dfd-a8e2-0278f3af30b4

// Package maintenance — op maintenance.fs-regroup-xml.
//
// Repairs the "one chapter per folder" layout (`<Book>/<Book> - N/<file>`, the
// shape internal/chaptershape recognises) in three categories. Spec and prod
// census: .claude/notes/fragment-merge-ops-2026-09-12.md.
//
//   - fragments: a real book imported as one single-file book row per chapter
//     folder. Apply moves every member's book_file rows onto one survivor,
//     creates a row only for a chapter path that has none, and soft-deletes the
//     emptied shells.
//   - duplicates: single-file rows whose files a multi-file book ALREADY owns
//     (the scan minted a second owner). Apply soft-deletes the duplicate shells
//     and leaves the owner and every book_file row as they are.
//   - chapter_folder_layout: ONE multi-file book whose files each sit in their
//     own `<Title> - N/` folder. Detection and dry-run reporting only; the apply
//     refuses (see fsLayoutApplyRefusal).
//
// Groups where some members are owned by another book and some are not
// ("mixed"), groups under the iTunes tree or a configured protected path
// ("protected"), and groups that would touch a book another group also touches
// ("overlap") are reported and never applied.
//
// Safety rules, each enforced in code below:
//   - No book_file row is ever deleted and no book is ever hard-deleted. Rows
//     are moved (MoveBookFilesToBookBulk) or created; shells go through
//     merge.SoftDeleteBook. The store slice this op uses has no delete method
//     for book_file rows at all.
//   - Default dryRun=true; an apply needs dryRun=false.
//   - Every mutation writes an OperationChange row under the op id, and an
//     apply without an op id refuses.
//   - The apply refuses while library.scan is queued or running, and holds the
//     scan stand-down for its whole write phase, aborting on a lost lease.
//   - A lookup error is never read as "no row": the group is skipped.
package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
)

func (p *Plugin) fsRegroupXMLDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.fs-regroup-xml",
		Preview: previewtest.PreviewSpec{Params: fsRegroupParams{}},
		Timeout: 120 * time.Minute,
		Run:     p.runFSRegroupXML,
	}
}

// runFSRegroupXML is the v2 shell around runFSRegroupXMLCore (rule R2 item 2).
func (p *Plugin) runFSRegroupXML(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	resume, raw, err := headRunCap(raw, reporter)
	if err != nil {
		return err
	}
	var params fsRegroupParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	params.resume = resume
	dryRun, err := opmode.ResolveDryRun("maintenance.fs-regroup-xml", params.DryRunSnake, params.DryRun)
	if err != nil {
		return err
	}
	if _, err := params.categorySet(); err != nil {
		return err
	}
	opsStore := p.deps.OpsStore()
	if opsStore == nil {
		return fmt.Errorf("database not initialized")
	}
	var anyStore any = opsStore
	if _, ok := anyStore.(fsRepairStore); !ok {
		return fmt.Errorf("fs-regroup-xml: store lacks the ledger or field-lock methods; refusing to run")
	}
	_, err = p.runFSRegroupXMLCore(ctx, params, fsRegroupEnv{
		t6g4Base: t6g4HeadBase(reporter, !dryRun, headT6G4Store{OpsStore: opsStore, deps: p.deps}, headT6G4Writer{store: opsStore}),
		Scan:     p.scans(),
	})
	return err
}
