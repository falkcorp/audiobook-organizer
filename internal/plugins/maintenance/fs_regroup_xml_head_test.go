// file: internal/plugins/maintenance/fs_regroup_xml_head_test.go
// version: 1.0.0
// guid: 659df362-5214-4dfd-a8e2-0278f3af30b4
// last-edited: 2026-12-07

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
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) fsRegroupXMLDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.fs-regroup-xml",
		Preview:     sdk.PreviewSpec{Params: fsRegroupParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Repair chapter-per-folder books (fragments, duplicates, layout)",
		Description: "Finds books laid out one chapter per folder (<Book>/<Book> - N/<file>) and sorts them into " +
			"fragments (one book row per chapter: merged onto one survivor, shells soft-deleted), duplicates " +
			"(rows whose files another book already owns: shells soft-deleted, owner untouched) and " +
			"chapter_folder_layout (one book whose files sit in per-chapter folders: reported only). Never " +
			"deletes a book_file row, skips the iTunes tree and protected paths, journals every change. " +
			"Default dry-run reports the per-group plan; set dryRun=false to apply.",
		// ResumeRestart with a checkpoint (run_cap.go). The writes are journaled
		// and re-checked under the merge lock, so a replan of a half-applied
		// group finishes it or reports it mixed; but limit is the canary
		// ("limit=1 for the first canary apply") and applied groups leave the
		// plan, so a plain re-run applied limit NEW groups, for up to twice the
		// approved count. A resume takes what limit has left.
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.fs-regroup-xml",
		// Declared write-set (dispatcher Gate 3b): this op never runs beside another
		// op that declares books or book_files -- missing-file-repoint,
		// recover-missing-files, merge-same-path-dupes and dedupe-book-file-rows
		// among them -- so no repoint can land between this op's path lookup and
		// its row create, and no other declared writer interleaves a whole-row
		// book write with its UpdateBook calls.
		Writes:       []sdk.Resource{sdk.ResBooks, sdk.ResBookFiles},
		Cancellable:  true,
		Isolate:      false,
		Timeout:      120 * time.Minute,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:          p.runFSRegroupXML,
	}
}

// runFSRegroupXML is the v2 shell around runFSRegroupXMLCore (rule R2 item 2).
func (p *Plugin) runFSRegroupXML(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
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
		Scan:     p.deps,
	})
	return err
}
