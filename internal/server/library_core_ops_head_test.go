// file: internal/server/library_core_ops_head_test.go
// guid: 97822896-0098-4108-a769-bb93f2846f4f

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterLibraryScanOp registers the "library.scan" v2 OperationDef.
func (s *Server) RegisterLibraryScanOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.libraryScanDef())
}

// RegisterLibraryImportOp registers the "library.import" v2 OperationDef — a
// manual, targeted import of one folder or file. Unlike library.scan it:
//   - never queues behind a full library scan (its ConcurrencyKey is
//     scan-process's, see below, not library.scan's);
//   - scans ONLY the given path (no full-library removal pass);
//   - validates the user-supplied path against configured import paths.
//
// It reuses the scanner's PerformScan (WalkDir handles both a directory and a
// single file), so a manual import goes through the exact same assembly + dedup +
// create pipeline as a scan — including (once wired) the import circuit breaker.
func (s *Server) RegisterLibraryImportOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.libraryImportDef())
}

// RegisterLibraryOrganizeOp registers the "library.organize" v2 OperationDef.
func (s *Server) RegisterLibraryOrganizeOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.libraryOrganizeDef())
}

// RegisterLibraryTranscodeOp registers the "library.transcode" v2 OperationDef.
func (s *Server) RegisterLibraryTranscodeOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.libraryTranscodeDef())
}

// libraryScanDef is HEAD's definition; its rationale is on libraryScanCommon.
func (s *Server) libraryScanDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              libraryScanOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Library Scan",
		Description:     "Scan the library root directory for new, changed, or removed audiobook files.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		// 24h, raised from 4h on 2026-08-16. The 4h ceiling was not a safety
		// margin, it was a guillotine: measured against the production library
		// (63,044 books) a full scan runs at ~208 books/min, so it needed ~5h and
		// was killed at 4h having reached 41%. Every full scan was structurally
		// guaranteed to die before finishing, and the timeout kill looks identical
		// to a hang. A stuck scan is caught by the liveness check-in below, which
		// is the mechanism actually suited to detecting "stopped making progress";
		// a wall-clock ceiling only has to be loose enough not to fire on healthy
		// work.
		Timeout: 24 * time.Hour,
		// ResumeRestart, not ResumeDrop. Under ResumeDrop a restart abandoned the
		// scan and marked it interrupted_dropped — 8 of the 9 scans in the 30 days
		// to 2026-08-16 ended that way, and not one library.scan has ever reached
		// `completed`. They were not crashing; they were being discarded by policy.
		//
		// Discovery checkpoints only after persisting a root. A restart
		// may safely repeat the partial root because folder IDs are stable.
		ResumePolicy:   opsregistry.ResumeRestart,
		ConcurrencyKey: "library.scan",
		// ConcurrencyKey alone serializes RUNS but does not stop a second row
		// being QUEUED behind the first, and the enqueue-time dedupe that would
		// have caught it compares params BYTE-FOR-BYTE. That comparison cannot
		// hold for this kind: HEAD merged the saved checkpoint
		// (resume_folder_path / resume_item_offset) into the row's params, so the
		// moment a scan has resumed even once its params no longer match a fresh
		// enqueue's. Every subsequent trigger logs "params differ — queueing a
		// second run" and stacks a duplicate. Observed on prod 2026-09-08: one
		// library.scan running at resume_count=2 with another queued behind it.
		//
		// AnyParams short-circuits the params comparison for this kind.
		// That is the safe direction HERE and only here: a library scan is
		// one-run-per-def — it walks the whole root, so a second scan is the same
		// work, not a different selection. The incident the default guards
		// against (prod 2026-08-21, approving more books while
		// metadata.batch-apply-cached ran) was a set-parameterized def whose
		// params ARE the work list; dropping a request there loses books.
		// library.scan carries no such list, so there is nothing to lose.
		DedupeQueuedRuns:    true,
		DedupeSameActorOnly: true, // Children must inherit the requesting actor’s grants.
		Permissions:         []auth.Permission{auth.PermScanTrigger},
		Capabilities:        []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p scanner.LibraryScanParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("library.scan: decode params: %w", err)
				}
			}
			_, err := libraryScanCore(ctx, p, libraryScanEnv{
				t7Env:  t7HeadCheckpointing(t7HeadEnv(reporter, true), reporter),
				Writer: headLibraryScan{s: s},
			})
			return err
		},
	}
}

// libraryImportDef is HEAD's definition; its rationale is on libraryImportNative.
func (s *Server) libraryImportDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              libraryImportOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Manual Import",
		Description:     "Import audiobooks from a specific folder or file (no full-library scan). The path must resolve under a configured import path.",
		DefaultPriority: opsregistry.PriorityHigh, // user-triggered, should not wait behind background scans
		NoWarmupWait:    true,                     // nor behind the post-restart warmup
		Cancellable:     true,
		Timeout:         4 * time.Hour,
		// ResumeRequeue: PerformScan skips cached and known files and links instead of
		// duplicating, so a re-run after a restart is safe.
		ResumePolicy: opsregistry.ResumeRequeue,
		// The import shares books.library.scan-process's ConcurrencyKey: the
		// two are the same folder scanner, and with their books per item
		// (libraryImportEffects) nothing else in their write sets keeps them
		// apart. Run together over one folder, the import's workers would
		// wait out the batch's holds on the same books and record them as
		// busy file failures; queued, the import runs once the batch is done
		// (batches are small), as it did when it held books for its run. Two
		// imports still never run at once. scan-process is core-only, so in
		// HEAD this key serializes imports alone, as "library.import" did.
		ConcurrencyKey: "library.scan-process",
		Permissions:    []auth.Permission{auth.PermScanTrigger},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p libraryImportParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("parse import params: %w", err)
				}
			}
			h := headLibraryScan{s: s}
			return libraryImportCore(ctx, p, libraryImportEnv{
				t7Env:  t7HeadEnv(reporter, true),
				Store:  headLibraryImport{s: s},
				Writer: h,
			})
		},
	}
}

// libraryOrganizeDef is HEAD's definition; its rationale is on libraryOrganizeNative.
func (s *Server) libraryOrganizeDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              libraryOrganizeOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Organize Library",
		Description:     "Move audiobook files into the canonical directory structure based on current metadata.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         4 * time.Hour,
		// ResumeRequeue: books already in place are filtered out, and a destination that
		// already exists is adopted rather than copied twice.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "library.organize",
		// library.organize moves and renames files library-wide, so it takes
		// library.organize on top of scan.trigger: the permission the other
		// file-moving routes (organize one book, relocate, restore, revert)
		// already require and library.transcode below declares. scan.trigger
		// alone was the whole requirement until 2026-12-03, which let a
		// scan-only role organize the library. scan.trigger stays declared
		// because the native kind's start requirement is derived from this
		// list (t7StartRequirement): dropping it would also drop the
		// books:scan floor every other scan-family kind keeps.
		//
		// Def permissions are enforced where a caller starts the op: the v1
		// trigger, retry and finish handlers, the v3 StartRun handler and the
		// native kind's start requirement. EnqueueOp does not check them, so
		// the library_organize schedule (EnqueueOp with no principal) still
		// runs. The post-scan auto-organize hook does not go through the op
		// at all: autoOrganizeScannedBooks calls PerformOrganize directly.
		Permissions:  []auth.Permission{auth.PermScanTrigger, auth.PermLibraryOrganize},
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p libraryOrganizeParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("library.organize: decode params: %w", err)
				}
			}
			_, err := libraryOrganizeCore(ctx, p, libraryOrganizeEnv{
				t7Env:  t7HeadEnv(reporter, true),
				Writer: headLibraryOrganize{s: s},
			})
			return err
		},
	}
}

// libraryTranscodeDef is HEAD's definition; its rationale is on libraryTranscodeNative.
func (s *Server) libraryTranscodeDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              libraryTranscodeOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Transcode to M4B",
		Description:     "Transcode an audiobook file to M4B format and register it as a new version.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         6 * time.Hour,
		// ResumeRequeue: a re-run from zero first looks for the output an
		// interrupted run already recorded (finishInterruptedTranscode) and
		// finishes that run instead of transcoding again and creating a second
		// version row for the same file. A run killed inside ffmpeg transcodes
		// again (the temp file is overwritten, the rename is atomic).
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "", // transcodes can run in parallel
		Permissions:    []auth.Permission{auth.PermLibraryOrganize},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p libraryTranscodeParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("transcode: decode params: %w", err)
				}
			}
			h := headLibraryTranscode{s: s}
			return libraryTranscodeCore(ctx, p, libraryTranscodeEnv{
				t7Env:    t7HeadEnv(reporter, true),
				Store:    h,
				Writer:   h,
				LockBook: s.lockApplyBookWith,
			})
		},
	}
}

func (h headLibraryTranscode) GetBookByID(id string) (*database.Book, error) {
	return h.s.Ops().GetBookByID(id)
}
