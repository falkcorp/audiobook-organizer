// file: internal/plugins/maintenance/repoint_book_file_rows_head_test.go
// guid: 0abb0201-6b24-43a3-8455-c8e7832cce82

// Package maintenance — op maintenance.repoint-book-file-rows.
//
// Repoints named MISSING book_file rows at a named file that is on disk and
// that no row owns, keeping the row's ID, track, book and history. On
// 2026-09-26 several books had a missing row while the exact audio file sat at
// another path nobody had a row for.
//
// WHY A NEW OP. The existing repairs derive the new path themselves and cannot
// be pointed at an explicit (row, path) pair:
//   - missing-file-repoint only handles its fixed shape rules;
//   - recover-missing-files needs a unique, unclaimed size match.
//
// GATES, per repoint {row_id, book_id, new_path[, allow_hash_mismatch]}. Each is
// checked at plan time and re-checked with os.Stat (and a fresh hash) at apply
// time, and a row that fails any of them is refused, never guessed:
//   - the row exists under book_id, and its recorded file is MISSING on disk
//     (only fs.ErrNotExist counts; any other stat error refuses);
//   - new_path exists and is a regular file (os.Stat follows a symlink; a
//     symlink is reported as a warning, not refused, because rows organized
//     with OrganizeMethod "symlink" point at one);
//   - neither new_path nor the row's old path is under an iTunes root or the
//     frozen books/itunes tree;
//   - no book_file row owns new_path. Every row counts, a Missing one too. The
//     claim set comes from one GetAllBookFilesCore pass, because
//     GetBookFileByPath is a single-owner CRC index that can hide a row; the
//     path lookup is consulted as well;
//   - new_path's size equals the row's recorded FileSize. A row with no size
//     (0) is refused unless it has a file_hash and new_path's hash equals it;
//   - a row whose hash differs from new_path's (same size) is refused unless
//     the item sets allow_hash_mismatch — a tag edit changes the hash — and the
//     mismatch is reported either way.
//
// The hash is filehash.BookFileHash, the one digest book_file.file_hash may
// hold (whole-file SHA-256 at or below 100 MB, sampled above). No audio decode.
//
// APPLY, per planned row, under the scan stand-down: ModifyBookFile reads the
// stored row under its stripe lock, re-checks that it is the row the plan saw,
// journals the WHOLE stored row as an OperationChange ("book_file_repoint")
// BEFORE changing anything (a journal failure writes nothing), then sets
// FilePath, clears Missing and stores the new hash. ModifyBookFile rewrites the
// path index and memdb and recomputes the book; the op recomputes the book once
// more itself so a failed recompute is reported, not only logged.
//
// It never deletes a row or a book, never changes Book.FilePath and never
// touches a file on disk. DRY RUN unless {"dry_run": false}.
package maintenance

import (
	"context"
	"encoding/json"
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (r *rbfReport) summary() string {
	mode := "LIVE"
	if r.DryRun {
		mode = "DRY RUN"
	}
	return fmt.Sprintf("%s: %d planned, %d refused, %d repointed, %d failed", mode, r.Planned, r.Refused, r.Repointed, r.Failed)
}

func (p *Plugin) repointBookFileRowsDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              rbfOpID,
		Preview:         sdk.PreviewSpec{Params: rbfParams{}},
		DisplayName:     "Repoint missing book_file rows at a named file",
		Description:     rbfHelp,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  rbfOpID,
		Writes:          []sdk.Resource{sdk.ResBookFiles},
		// A re-run is safe: a repointed row's file is present, so it is refused
		// at the old-path-missing gate.
		ResumePolicy: sdk.ResumeRequeue,
		Cancellable:  true,
		Liveness:     sdk.LivenessManual,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:          p.runRepointBookFileRows,
	}
}

func (p *Plugin) runRepointBookFileRows(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params rbfParams
	if err := decodeStrictParams(raw, &params); err != nil {
		return fmt.Errorf("%s: decode params: %w", rbfOpName, err)
	}
	if _, err := params.dryRun(); err != nil {
		return err
	}
	ops := p.deps.OpsStore()
	if ops == nil {
		return fmt.Errorf("database not initialized")
	}
	store, ok := any(ops).(rbfStore)
	if !ok {
		return fmt.Errorf("%s: store cannot repoint book_file rows; refusing to run", rbfOpName)
	}
	// Fail closed: without resolvable iTunes roots the op cannot prove a path
	// is outside them.
	roots, err := itunesProtectedRoots()
	if err != nil {
		return fmt.Errorf("%s: resolve iTunes roots: %w", rbfOpName, err)
	}
	report, runErr := repointBookFileRows(ctx, rbfEnv{store: store, itunesRoots: roots, scan: p.deps}, params, reporter)
	if report != nil {
		if sErr := registry.ReporterSetResult(reporter, report); sErr != nil {
			reporter.Logger().Warn(rbfOpName+": result not persisted", "err", sErr)
		}
		reporter.Logger().Info(rbfOpName+" complete", "summary", report.summary())
	}
	return runErr
}

// repointBookFileRows plans every repoint and, on a live run, applies the
// planned ones. The list is hand-picked and small (rbfMaxRepoints), so it runs
// sequentially; the one whole-library read is the claim pass, done once per
// phase.
func repointBookFileRows(ctx context.Context, env rbfEnv, params rbfParams, reporter sdk.Reporter) (*rbfReport, error) {
	if env.allCores == nil {
		store := env.store
		env.allCores = func() ([]database.BookFileCore, error) {
			return database.AllBookFilesCoreIncludingRetired(store)
		}
	}
	if env.newAudio == nil {
		env.newAudio, _ = database.AsCapability[rbfNewAudioWriter](env.store)
	}
	if env.journal == nil {
		if j, ok := any(env.store).(rbfJournalReader); ok {
			env.journal = j.GetOperationChanges
		}
	}
	core := t6g6HeadEnv(reporter, false)
	// The progress hook keeps HEAD's "progress not recorded" warning, which
	// the generic hook would drop with the error.
	core.Progress = func(done, total int, msg string) { rbfProgress(reporter, done, total, msg) }
	core.StandDown = t6g6HeadStandDown(env.scan, reporter)
	return repointBookFileRowsCore(ctx, env, params, core)
}

// rbfProgress stamps liveness. A failed progress write is logged, not fatal.
func rbfProgress(reporter sdk.Reporter, done, total int, msg string) {
	if reporter == nil {
		return
	}
	if err := reporter.UpdateProgress(done, total, msg); err != nil {
		reporter.Logger().Warn(rbfOpName+": progress not recorded", "err", err)
	}
}
