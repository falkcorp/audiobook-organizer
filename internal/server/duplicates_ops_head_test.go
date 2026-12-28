// file: internal/server/duplicates_ops_head_test.go
// guid: a1b7413a-3dac-4ee5-a800-4eb330507967

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"
)

// RegisterBookDedupScanOp registers the "dedup.book-scan" v2 OperationDef.
func (s *Server) RegisterBookDedupScanOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.bookDedupScanDef())
}

// RegisterBookMergeOp registers the "dedup.book-merge" v2 OperationDef.
func (s *Server) RegisterBookMergeOp(reg *headops.Registry) error {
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
func (s *Server) RegisterBookCombineOp(reg *headops.Registry) error {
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
func (s *Server) RegisterAuthorDedupScanOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.authorDedupScanDef())
}

// RegisterSeriesDedupScanOp registers the "dedup.series-scan" v2 OperationDef.
func (s *Server) RegisterSeriesDedupScanOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.seriesDedupScanDef())
}

// RegisterSeriesDedupOp registers the "dedup.series-dedup" v2 OperationDef.
func (s *Server) RegisterSeriesDedupOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.seriesDedupDef())
}

// RegisterSeriesPruneOp registers the "dedup.series-prune" v2 OperationDef.
// NOTE: series-prune logic is not extracted because it is entirely implemented
// by s.executeSeriesPrune in duplicates_handlers.go.
func (s *Server) RegisterSeriesPruneOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.seriesPruneDef())
}

// RegisterSeriesMergeOp registers the "dedup.series-merge" v2 OperationDef.
func (s *Server) RegisterSeriesMergeOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.seriesMergeDef())
}

// RegisterSeriesNormalizeOp registers the "dedup.series-normalize" v2 OperationDef.
// NOTE: series-normalize is not extracted because it depends on server-owned
// services: s.organizeService.ReOrganizeInPlace and s.runBulkWriteBack.
func (s *Server) RegisterSeriesNormalizeOp(reg *headops.Registry) error {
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
func (s *Server) headDedupScanEnv(rep taskkit.Reporter) dedupScanEnv {
	return dedupScanEnv{
		t7Env:    t7HeadEnv(rep, true),
		Store:    headDedupScan{s: s},
		Cache:    s.dedupCache,
		Activity: headT7Activity{w: s.activityWriter},
	}
}

// bookDedupScanDef is HEAD's definition; its rationale is on bookDedupScanNative.
func (s *Server) bookDedupScanDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      dedupBookScanOpID,
		Timeout: 2 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
func (s *Server) bookMergeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      dedupBookMergeOpID,
		Timeout: 1 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
func (s *Server) bookCombineDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      dedupBookCombineOpID,
		Timeout: 1 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
func (s *Server) authorDedupScanDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      dedupAuthorScanOpID,
		Timeout: 1 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
func (s *Server) seriesDedupScanDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      dedupSeriesScanOpID,
		Timeout: 1 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
func (s *Server) seriesDedupDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      dedupSeriesDedupOpID,
		Preview: previewtest.PreviewSpec{Params: dedup.SeriesDedupParams{}},
		Timeout: 2 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
				Scan:   s.scanGate(),
			})
			return err
		},
	}
}

// seriesPruneDef is HEAD's definition; its rationale is on seriesPruneNative.
func (s *Server) seriesPruneDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      dedupSeriesPruneOpID,
		Timeout: 2 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
func (s *Server) seriesMergeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      dedupSeriesMergeOpID,
		Timeout: 1 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
				Scan:   s.scanGate(),
			})
		},
	}
}

// seriesNormalizeDef is HEAD's definition; its rationale is on seriesNormalizeNative.
func (s *Server) seriesNormalizeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      dedupSeriesNormalizeOpID,
		Timeout: 4 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
