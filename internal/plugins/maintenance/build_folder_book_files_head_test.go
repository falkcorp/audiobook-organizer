// file: internal/plugins/maintenance/build_folder_book_files_head_test.go
// version: 1.0.0
// guid: 33500254-111f-4cfe-af9d-adb6aa8649ae
// last-edited: 2026-12-07

// Package maintenance — op maintenance.build-folder-book-files.
//
// Builds book_file rows, one per audio file, for books ABS lists that own no
// book_file row at all while their file_path is a folder full of audio.
//
// THE POPULATION (zero-duration investigation, 2026-09-25, "class C"): about
// 1,400 primary + organized books with zero book_file rows and a nil or 0
// Duration, whose folder holds 10-142 audio files. ABS sums row durations and
// falls back to book.Duration only when there are no rows, so these read as 0.
// maintenance.duration-backfill cannot fix them: with no rows it probes
// book.FilePath, which is a directory, and records a read error.
//
// WHY A SIBLING OP AND NOT A MODE OF AN EXISTING ONE. Three ops create rows for
// rowless books; none has this scope or can reach this population:
//   - relink-unlinked-books classifies with nil durations, so ClassifyDir sends
//     every multi-file folder to review. Its apply loop is sequential.
//   - probe-directory-books probes, but re-runs ClassifyDir as a GATE. Any
//     folder whose files carry chapter titles ("01 - Arrival", "02 - The Road")
//     has several distinct stems and stays in review. These books are already
//     single ABS items; the owner approved building their rows from the folder,
//     so here the classifier verdict is reported per book (looks_multi_work),
//     never used to refuse.
//   - the legacy backfill-book-files job has no scope, no ownership check, no
//     iTunes guard, no book_ids and no track numbers.
//
// The row builder is shared: buildBookFileFor (relink_unlinked.go) stats the
// file and fills Duration via bookfileaudio.EnsureDuration, and the rows go in
// through BatchCreateBookFiles, which recomputes the book's aggregates once.
//
// SAFETY
//   - Scope is database.ABSLibraryFilter, the predicate the ABS handler lists
//     by, so this repairs exactly the books ABS shows.
//   - A file already referenced by another live book (a book_file row at the
//     path, via BookFilesAtPath, or a book whose file_path IS the file, via
//     LiveBookIDsAtPath) is skipped and reported, never claimed twice.
//   - Both lookups fail closed: while memdb is not serving (about 130s after a
//     restart) BookFilesAtPath errors, and the op aborts rather than reading
//     "unavailable" as "unowned".
//   - Nothing under the iTunes tree (books/itunes/**) is touched.
//   - No UpdateBook call: the only write is the additive BatchCreateBookFiles.
//   - DRY RUN unless {"apply": true}. The dry run probes too, so it reports the
//     per-book duration it would write.
package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) buildFolderBookFilesDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          t6g2BuildFolderBookFilesID,
		Preview:     sdk.PreviewSpec{Params: folderBuildParams{}},
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "maintenance",
		DisplayName: t6g2BuildFolderBookFilesTitle,
		Description: t6g2BuildFolderBookFilesHelp,
		// ResumeRestart with a checkpoint (run_cap.go). A re-run is otherwise
		// safe: only rowless books are in scope, "no rows" is re-checked under
		// the write, and each book's rows are one atomic batch. But a built book
		// leaves scope, so a plain re-run of limit:N built the NEXT N, for up to
		// twice the approved count; a resume takes what limit has left.
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityNormal,
		// Shares relink's key: relink, probe-directory-books and this op all
		// create rows for rowless books, and two of them at once would each
		// see the other's half-built state.
		ConcurrencyKey: "maintenance.relink-unlinked-books",
		Cancellable:    true,
		Isolate:        false,
		Timeout:        240 * time.Minute,
		Capabilities:   []sdk.Capability{sdk.CapLibraryRead, sdk.CapFilesRead, sdk.CapLibraryWrite},
		Run:            p.runBuildFolderBookFiles,
	}
}

func (p *Plugin) runBuildFolderBookFiles(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	resume, raw, err := headRunCap(raw, reporter)
	if err != nil {
		return err
	}
	params := folderBuildParams{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	if params.Limit < 0 {
		return fmt.Errorf("invalid params: limit must be >= 0")
	}
	ops := p.deps.OpsStore()
	if ops == nil {
		return fmt.Errorf("database not initialized")
	}
	store, ok := any(ops).(folderBuildStore)
	if !ok {
		// Without the path lookups the ownership check cannot run, and
		// building without it could claim another book's files.
		return fmt.Errorf("store %T cannot list book_file rows by path; refusing to build without the ownership check", ops)
	}
	params.resume = resume
	report, err := buildFolderBookFiles(ctx, store, params, reporter)
	if report != nil {
		if serr := registry.ReporterSetResult(reporter, report); serr != nil {
			return errors.Join(err, fmt.Errorf("persist result: %w", serr))
		}
	}
	return err
}

// buildFolderBookFiles is the op body, separated from the plugin wiring so
// tests can hand it a store directly. The store is both the read side and the
// row creator; the pool is HEAD's, one worker per CPU.
func buildFolderBookFiles(ctx context.Context, store folderBuildStore, params folderBuildParams, reporter sdk.Reporter) (*folderBuildReport, error) {
	env := headT6G2Env(nil, reporter)
	env.Items = headT6G2Items(reporter, runtime.NumCPU())
	return buildFolderBookFilesCore(ctx, store, store, params, env)
}
