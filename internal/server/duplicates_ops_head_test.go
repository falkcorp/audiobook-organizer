// file: internal/server/duplicates_ops_head_test.go
// guid: a1b7413a-3dac-4ee5-a800-4eb330507967

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterBookDedupScanOp registers the "dedup.book-scan" v2 OperationDef.
func (s *Server) RegisterBookDedupScanOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.bookDedupScanDef())
}

// RegisterBookMergeOp registers the "dedup.book-merge" v2 OperationDef.
func (s *Server) RegisterBookMergeOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.bookMergeDef())
}

// RegisterBookCombineOp registers the "dedup.book-combine" v2 OperationDef:
// POST /audiobooks/combine ("Merge into one book") runs here instead of inside
// the HTTP request. A combine moves every selected book's files onto the
// survivor and journals each step; on a library of thousands of multi-file
// books that took long enough to hang the page, which is why the handler only
// checks the request (merge.PreflightCombine) and queues this op.
//
// ConcurrencyKey is dedup.book-merge's: a combine and a merge that name the
// same books queue behind each other instead of interleaving (the service's
// own merge lock serializes the writes either way; the key keeps the queued
// ops from racing on the pre-checks).
//
// The op's own id is the combine's undo operation: reverting it
// (POST /operations/:id/revert) undoes the combine, and the result payload
// carries that id.
//
// The run honours its context between the absorbed books (CombineOptions.Context):
// the 1h Timeout (or a server shutdown) stops the combine before the next book
// rather than leaving it running, with the merge lock held, after the operation
// was reported timed out. The stop is stored as a failed, incomplete result
// carrying the undo ids, which the page words as "stopped part-way, Undo puts
// back what it changed". The op stays Cancellable:false: a user cancel would be
// the same part-way stop, which is not something to offer on a button.
func (s *Server) RegisterBookCombineOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.bookCombineDef())
}

// RegisterAuthorDedupScanOp registers the "dedup.author-scan" v2 OperationDef.
//
// maintenance.author-dedup-scan ran a second copy until 2026-10-13 (04-P14a); its
// FormerID alias was dropped 2026-10-31 after a soak in which nothing used it
// (P14A-SOAK). The dedup_refresh scheduler task enqueues this def. The retired
// copy computed the groups and threw them away (no cache, no
// reviewed-group filter), at threshold 0.85 against this one's 0.9, so nothing was
// ported. Its cron (0 1 * * *) was never driven by a task, so no schedule moves.
// NOTE: The author-scan logic is not extracted because the only server-side
// step beyond calling dedup.FindDuplicateAuthors is s.filterReviewedAuthorGroups,
// which depends on server-owned state that cannot be cleanly injected.
func (s *Server) RegisterAuthorDedupScanOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.authorDedupScanDef())
}

// RegisterSeriesDedupScanOp registers the "dedup.series-scan" v2 OperationDef.
func (s *Server) RegisterSeriesDedupScanOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.seriesDedupScanDef())
}

// RegisterSeriesDedupOp registers the "dedup.series-dedup" v2 OperationDef.
func (s *Server) RegisterSeriesDedupOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.seriesDedupDef())
}

// RegisterSeriesPruneOp registers the "dedup.series-prune" v2 OperationDef.
// NOTE: series-prune logic is not extracted because it is entirely implemented
// by s.executeSeriesPrune in duplicates_handlers.go.
func (s *Server) RegisterSeriesPruneOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.seriesPruneDef())
}

// RegisterSeriesMergeOp registers the "dedup.series-merge" v2 OperationDef.
func (s *Server) RegisterSeriesMergeOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.seriesMergeDef())
}

// RegisterSeriesNormalizeOp registers the "dedup.series-normalize" v2 OperationDef.
// NOTE: series-normalize is not extracted because it depends on server-owned
// services: s.organizeService.ReOrganizeInPlace and s.runBulkWriteBack.
func (s *Server) RegisterSeriesNormalizeOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.seriesNormalizeDef())
}

// dedupStoreReady is the check every HEAD shell makes before it runs a body: the
// library store must be initialized. A native shell does the same with t7NeedStore.
func (s *Server) dedupStoreReady(id string) error {
	if s.storeForWiring() == nil {
		return fmt.Errorf("%s: database not initialized", id)
	}
	return nil
}

// headDedupScanEnv is the scan env HEAD's shells hand a core.
func (s *Server) headDedupScanEnv(rep opsregistry.Reporter) dedupScanEnv {
	return dedupScanEnv{
		t7Env:    t7HeadEnv(rep, true),
		Store:    headDedupScan{s: s},
		Cache:    s.dedupCache,
		Activity: headT7Activity{w: s.activityWriter},
	}
}

// bookDedupScanDef is HEAD's definition; its rationale is on bookDedupScanNative.
func (s *Server) bookDedupScanDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              dedupBookScanOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "dedup",
		DisplayName:     "Book Duplicate Scan",
		Description:     "Scan all audiobooks for duplicates using hash, folder, and metadata-based matching.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		// ResumeRequeue: read-only, so a re-run after a restart is just the scan again.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "dedup.book-scan",
		Permissions:    []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p dedup.BookDedupScanParams
			// Empty params are legitimate (four of these ops take none at
			// all); only a NON-empty blob has to parse. This is the guard the
			// rest of the v2 ops use, and both directions are asserted by the
			// params-decode contract test in op_params_decode_test.go.
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("dedup.book-scan: decode params: %w", err)
				}
			}
			if err := s.dedupStoreReady(dedupBookScanOpID); err != nil {
				return err
			}
			_, err := bookDedupScanCore(ctx, s.headDedupScanEnv(reporter))
			return err
		},
	}
}

// bookMergeDef is HEAD's definition; its rationale is on bookMergeNative.
func (s *Server) bookMergeDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              dedupBookMergeOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "dedup",
		DisplayName:     "Book Merge",
		Description:     "Merge a set of duplicate audiobooks, keeping one and deleting the others.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         1 * time.Hour,
		// ResumeRequeue: built for replay; a loser already trashed into this merge's group is
		// admitted untouched, so a re-run never merges twice.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "dedup.book-merge",
		Permissions:    []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p dedup.BookMergeParams
			// Empty params are legitimate (four of these ops take none at
			// all); only a NON-empty blob has to parse. This is the guard the
			// rest of the v2 ops use, and both directions are asserted by the
			// params-decode contract test in op_params_decode_test.go.
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("dedup.book-merge: decode params: %w", err)
				}
			}
			if err := s.dedupStoreReady(dedupBookMergeOpID); err != nil {
				return err
			}
			_, err := bookMergeCore(ctx, p, bookMergeEnv{
				t7Env:  t7HeadEnv(reporter, true),
				Writer: s.headDedupOps(),
			})
			return err
		},
	}
}

// bookCombineDef is HEAD's definition; its rationale is on bookCombineNative.
func (s *Server) bookCombineDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              dedupBookCombineOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "dedup",
		DisplayName:     "Book Combine",
		Description:     "Combine several single-file books into one multi-file book on the kept book; the absorbed books go to the trash and the combine can be undone.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     false,
		Timeout:         1 * time.Hour,
		// ResumeRequeue: a re-run after a partial combine is refused before any write
		// (SoftDeletedInputError), so it fails cleanly, never moves files twice, and the
		// pending journal stays revertible.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "dedup.book-merge",
		Permissions:    []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p dedup.BookCombineParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("dedup.book-combine: decode params: %w", err)
				}
			}
			if err := bookCombineValidate(p); err != nil {
				return err
			}
			if err := s.dedupStoreReady(dedupBookCombineOpID); err != nil {
				return err
			}
			_, err := bookCombineCore(ctx, p, bookCombineEnv{
				t7Env:  t7HeadEnv(reporter, true),
				Writer: s.headDedupOps(),
			})
			return err
		},
	}
}

// authorDedupScanDef is HEAD's definition; its rationale is on authorDedupScanNative.
func (s *Server) authorDedupScanDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              dedupAuthorScanOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "dedup",
		DisplayName:     "Author Duplicate Scan",
		Description:     "Scan all authors for duplicates using fuzzy name matching.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         1 * time.Hour,
		// ResumeRequeue: read-only, so a re-run after a restart is just the scan again.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "dedup.author-scan",
		Permissions:    []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p dedup.AuthorDedupScanParams
			// Empty params are legitimate (four of these ops take none at
			// all); only a NON-empty blob has to parse. This is the guard the
			// rest of the v2 ops use, and both directions are asserted by the
			// params-decode contract test in op_params_decode_test.go.
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("dedup.author-scan: decode params: %w", err)
				}
			}
			if err := s.dedupStoreReady(dedupAuthorScanOpID); err != nil {
				return err
			}
			_, err := authorDedupScanCore(ctx, s.headDedupScanEnv(reporter))
			return err
		},
	}
}

// seriesDedupScanDef is HEAD's definition; its rationale is on seriesDedupScanNative.
func (s *Server) seriesDedupScanDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              dedupSeriesScanOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "dedup",
		DisplayName:     "Series Duplicate Scan",
		Description:     "Scan all series for duplicates using exact and sub-series matching.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         1 * time.Hour,
		// ResumeRequeue: read-only, so a re-run after a restart is just the scan again.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "dedup.series-scan",
		Permissions:    []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p dedup.SeriesDedupScanParams
			// Empty params are legitimate (four of these ops take none at
			// all); only a NON-empty blob has to parse. This is the guard the
			// rest of the v2 ops use, and both directions are asserted by the
			// params-decode contract test in op_params_decode_test.go.
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("dedup.series-scan: decode params: %w", err)
				}
			}
			if err := s.dedupStoreReady(dedupSeriesScanOpID); err != nil {
				return err
			}
			_, err := seriesDedupScanCore(ctx, s.headDedupScanEnv(reporter))
			return err
		},
	}
}

// seriesDedupDef is HEAD's definition; its rationale is on seriesDedupNative.
func (s *Server) seriesDedupDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:          dedupSeriesDedupOpID,
		Preview:     opsregistry.PreviewSpec{Params: dedup.SeriesDedupParams{}},
		Liveness:    opsregistry.LivenessManual,
		Plugin:      "dedup",
		DisplayName: "Series Deduplication",
		Description: "Merge all series with identical normalized names, reassigning their books. " +
			"Defaults to dry_run=true, which reports what WOULD merge without writing; " +
			"pass dry_run=false to apply.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		// ResumeRequeue: groups are recomputed each run, so series already merged no longer
		// group and a half-finished group is regrouped and finished.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "dedup.series-dedup",
		Permissions:    []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p dedup.SeriesDedupParams
			// Empty params are legitimate (four of these ops take none at
			// all); only a NON-empty blob has to parse. This is the guard the
			// rest of the v2 ops use, and both directions are asserted by the
			// params-decode contract test in op_params_decode_test.go.
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("dedup.series-dedup: decode params: %w", err)
				}
			}
			// Absent dry_run means TRUE. This op deletes series rows and had
			// no preview at all before TODO.md L3966, so the default has to be
			// the safe one; a caller that wants the writes says so explicitly.
			// Both spellings go through opmode.ResolveDryRun, which refuses a
			// body that states them with different values, before the op
			// touches anything.
			dryRun, modeErr := opmode.ResolveDryRun(dedupSeriesDedupOpID, p.DryRun, p.DryRunCamel)
			if modeErr != nil {
				return modeErr
			}
			if err := s.dedupStoreReady(dedupSeriesDedupOpID); err != nil {
				return err
			}
			h := s.headDedupOps()
			// Scan: s is the ScanStandDownController — the *Server methods in
			// server_maintenance_deps.go satisfy it.
			_, err := seriesDedupCore(ctx, seriesDedupEnv{
				t7Env:  t7HeadEnv(reporter, !dryRun),
				Store:  h,
				Writer: h,
				Scan:   s,
			})
			return err
		},
	}
}

// seriesPruneDef is HEAD's definition; its rationale is on seriesPruneNative.
func (s *Server) seriesPruneDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              dedupSeriesPruneOpID,
		FormerIDs:       []string{"maintenance.series-prune"},
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "dedup",
		DisplayName:     "Series Prune",
		Description:     "Merge duplicate series and delete orphan series with no books.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		// ResumeRequeue: groups and orphans are recomputed from current rows each run, so a
		// re-run never merges or repoints the same series twice.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "dedup.series-prune",
		// Writes: repoints books between series and deletes series rows, so
		// the write-set gate serializes it against the other series writers
		// (series-normalize, series-merge, entities.series-rename) and
		// repairs.apply, whose series prune fixer applies these same cores
		// one row at a time.
		Writes:       []opsregistry.Resource{opsregistry.ResSeries},
		Permissions:  []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p dedup.SeriesPruneParams
			// Empty params are legitimate (four of these ops take none at
			// all); only a NON-empty blob has to parse. This is the guard the
			// rest of the v2 ops use, and both directions are asserted by the
			// params-decode contract test in op_params_decode_test.go.
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("dedup.series-prune: decode params: %w", err)
				}
			}
			if err := s.dedupStoreReady(dedupSeriesPruneOpID); err != nil {
				return err
			}
			return seriesPruneCore(ctx, seriesPruneEnv{
				t7Env:  t7HeadEnv(reporter, true),
				Writer: s.headDedupOps(),
			})
		},
	}
}

// seriesMergeDef is HEAD's definition; its rationale is on seriesMergeNative.
func (s *Server) seriesMergeDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              dedupSeriesMergeOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "dedup",
		DisplayName:     "Series Merge",
		Description:     "Merge multiple series into one, reassigning all books and optionally renaming.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         1 * time.Hour,
		// ResumeRestart with a checkpoint (seriesMergeCheckpoint): the
		// authors to link are read from the series rows the merge deletes, so
		// they are checkpointed before the first write and a resumed run
		// links them too. The rest of the merge is replay-safe (a moved book
		// is skipped, a renamed series is not renamed again, a deleted series
		// is not deleted again).
		ResumePolicy:   opsregistry.ResumeRestart,
		ConcurrencyKey: "dedup.series-merge",
		// Writes: renames the kept series, so the write-set gate serializes it
		// against entities.series-rename and series-normalize.
		Writes:       []opsregistry.Resource{opsregistry.ResSeries},
		Permissions:  []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p dedup.SeriesMergeParams
			// Empty params are legitimate (four of these ops take none at
			// all); only a NON-empty blob has to parse. This is the guard the
			// rest of the v2 ops use, and both directions are asserted by the
			// params-decode contract test in op_params_decode_test.go.
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("dedup.series-merge: decode params: %w", err)
				}
			}
			if err := s.dedupStoreReady(dedupSeriesMergeOpID); err != nil {
				return err
			}
			// The checkpoint rides in params: resumeRestart overlays it.
			var ck seriesMergeCheckpoint
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &ck); err != nil {
					return fmt.Errorf("dedup.series-merge: decode checkpoint: %w", err)
				}
			}
			// Scan: s is the ScanStandDownController.
			return seriesMergeCore(ctx, p, ck, seriesMergeEnv{
				t7Env:  t7HeadCheckpointing(t7HeadEnv(reporter, true), reporter),
				Writer: s.headDedupOps(),
				Scan:   s,
			})
		},
	}
}

// seriesNormalizeDef is HEAD's definition; its rationale is on seriesNormalizeNative.
func (s *Server) seriesNormalizeDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              dedupSeriesNormalizeOpID,
		FormerIDs:       []string{"maintenance.series-normalize"},
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "dedup",
		DisplayName:     "Series Name Normalization",
		Description:     "Strip contamination from series names, merge sub-series, and re-organize affected books.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         4 * time.Hour,
		// ResumeRestart with a checkpoint (seriesNormalizeCheckpoint): the
		// renames commit before the organize and write-back, and a run from
		// zero finds no contaminated name left, so it would never move those
		// files or rewrite those tags. The worklist and the stripped positions
		// are checkpointed before the first rename, the organize cursor as it
		// advances; resumeRestart overlays them onto params.
		ResumePolicy:   opsregistry.ResumeRestart,
		ConcurrencyKey: "dedup.series-normalize",
		// Writes: renames series, so the write-set gate serializes it against
		// entities.series-rename and dedup.series-merge.
		Writes: []opsregistry.Resource{opsregistry.ResSeries},
		// library.organize as well as library.edit_metadata: every run
		// reorganizes the books whose series it changed (seriesNormalizeCore ->
		// OrganizeBook -> ReOrganizeInPlaceRecorded -> CommitLanding), so every
		// run moves files, and library.edit_metadata "does NOT grant
		// file-mutation rights" (auth/permissions.go). It takes no params, so
		// there is no param condition for opaccess.FileMoveStartPermissions to
		// judge; the requirement belongs on the definition, which the v2
		// routes (start, retry, finish), ops v3 and the native task API (start
		// and decide, through t7Common's Perms.Start) all read. A scheduled or
		// maintenance run enqueues with no principal and is not asked.
		Permissions:  []auth.Permission{auth.PermLibraryEditMetadata, auth.PermLibraryOrganize},
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p dedup.SeriesNormalizeParams
			// Empty params are legitimate (four of these ops take none at
			// all); only a NON-empty blob has to parse. This is the guard the
			// rest of the v2 ops use, and both directions are asserted by the
			// params-decode contract test in op_params_decode_test.go.
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("dedup.series-normalize: decode params: %w", err)
				}
			}
			if err := s.dedupStoreReady(dedupSeriesNormalizeOpID); err != nil {
				return err
			}
			// The checkpoint fields ride in params: resumeRestart overlays the
			// saved checkpoint onto them. A fresh run has none.
			var ck seriesNormalizeCheckpoint
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &ck); err != nil {
					return fmt.Errorf("dedup.series-normalize: decode checkpoint: %w", err)
				}
			}
			// Absent dry_run means a dry run (opmode.ResolveDryRun): a caller
			// that wants the writes says so, as the scheduler does.
			dryRun, modeErr := opmode.ResolveDryRun(dedupSeriesNormalizeOpID, p.DryRun, p.DryRunCamel)
			if modeErr != nil {
				return modeErr
			}
			h := s.headSeriesNormalize()
			return seriesNormalizeCore(ctx, ck, seriesNormalizeEnv{
				t7Env:  t7HeadCheckpointing(t7HeadEnv(reporter, !dryRun), reporter),
				Store:  h,
				Writer: h,
			})
		},
	}
}
