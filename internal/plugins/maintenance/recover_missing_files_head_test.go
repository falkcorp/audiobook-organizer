// file: internal/plugins/maintenance/recover_missing_files_head_test.go
// guid: d755b740-4a9d-4cee-8b05-2e9c923bf799

// Package maintenance — RECOVER missing book_file rows by matching their recorded
// FileSize to real files on disk, for the rows that maintenance.missing-file-repoint
// (name-shape derivation) could NOT recover.
//
// 🔴 RELATIONSHIP TO REPOINT. Run maintenance.missing-file-repoint FIRST. That op
// recovers a missing row when it can DERIVE the new path from the old one's shape
// (a per-track subdirectory flattened into one padded file, or the owning single-file
// book's own path). This op handles the RESIDUE: rows whose bytes were renamed to
// something the shape rules cannot guess. Repoint's fixes drop out of this op's
// population automatically — a repointed row is no longer missing, so it is not
// selected here.
//
// 🔴 WHY A NEW OP, NOT AN APPLY FLAG ON REPOINT. Different candidate discovery, with a
// different cost. Repoint stats one derived candidate per row inline. This op has to
// build a whole-tree inventory of every file on disk keyed by size, then match against
// it — an O(files-on-disk) directory walk that repoint's cheap per-row path must never
// pay. Folding one into the other would make the common case expensive.
//
// 🔴 WHY SIZE MATCHING IS SAFE HERE. Byte-size alone is weak identity — audio files
// collide on size readily — so this op NEVER repoints on size alone. It repoints a row
// only when the match is BIDIRECTIONALLY UNIQUE against UNCLAIMED files: exactly one
// file of that size (and extension) that NO book_file row currently points at, wanted
// by exactly one missing row. Anything else (two candidate files, two rows wanting one
// file, an extension mismatch) is refused and reported, never guessed. This generalizes
// repoint's `claimed`/collision guards from "derived target" to "size-keyed candidate".
//
// SCOPE (this op = Branch A + B + C):
//   - Branch A — IN-TREE REPOINT (DB-only, zero I/O): the unique unclaimed candidate is
//     under RootDir. Rewrite FilePath; never move bytes, never delete a row.
//   - Branch B — REFLINK (opt-in via reflinkOutside, file-I/O, zero DB writes): the unique
//     unclaimed candidate lives ONLY under a source dir (SourceDirs). Clone (reflink, CoW)
//     the source bytes back to the row's own in-tree FilePath so the row resolves again.
//     Same bidirectional-uniqueness gate as Branch A. Never moves/deletes/overwrites (an
//     existing dst is refused) and never writes the row — it already points at that path.
//   - Branch C — CENSUS: everything else is classified and reported, not acted on:
//     "outside"  — the only candidate(s) live under a source dir; a reflink candidate.
//     Acted on only when reflinkOutside is set (Branch B), otherwise just censused.
//     "nowhere"  — no file of that size exists anywhere walked. Residue.
//     "ambiguous"/"size-collision"/"ext-mismatch"/"no-size" — refused, with the reason.
//
// ⚠️ SCAN INTERLOCK (enforced at runtime as of PR #3080), same as mark-missing/repoint:
// on apply=true this op cooperatively stands the library scanner down for its write
// phase (acquires the scan stand-down, renews it per write, aborts if the lease lapses).
// This op matches against an inventory SNAPSHOT that may be minutes stale, so standing
// the scan down while it writes stops a scan from moving files underneath the rewrite.
// The write-time re-stat interlock below is the second line of defense: each candidate
// is re-stat'd immediately before its book's rows are written; a disagreement skips
// the row rather than writing it stale. The stat pass and the write are one book
// apart, not one row apart (see bookfile_batch_write.go).
package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"
)

func (p *Plugin) recoverMissingFilesDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.recover-missing-files",
		Preview: previewtest.PreviewSpec{Params: recoverMissingParams{}},
		// 4h, the retired job's budget (maintenance.DefaultPolicy). The undeclared
		// default is 120 minutes, which would be a regression for the job's callers on
		// a full-library pass over a NAS. LivenessRunItems is a stall watchdog, not a
		// run-length bound, so it does not substitute for this.
		Timeout: 4 * time.Hour,
		Run: func(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
			return p.runRecoverMissingFiles(ctx, raw, reporter)
		},
	}
}

func (p *Plugin) runRecoverMissingFiles(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	var params recoverMissingParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("recover-missing-files: decode params: %w", err)
		}
	}
	env := recoverMissingFilesEnv{
		t6g6Env: t6g6HeadEnv(reporter, params.Apply),
		RootDir: p.deps.RootDir,
		ResolveReport: func(explicit string) (string, error) {
			return p.resolveReportPath(explicit, opReportFileName(reporter, "recover-missing-files"))
		},
	}
	env.StandDown = t6g6HeadStandDown(p.scans(), reporter)
	// A nil OpsStore leaves the env's store and writer nil (a typed-nil adapter
	// would hide it), so the core's "database not initialized" check still fires.
	if store := p.deps.OpsStore(); store != nil {
		env.Store = t6g6HeadStore{OpsStore: store}
		env.Writer = store
	}
	return recoverMissingFilesCore(ctx, params, env)
}
