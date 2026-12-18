// file: internal/server/head_op_registrars_test.go
// guid: 97593f2e-2eb9-4c8a-a428-1c8f72890056

// head_op_registrars_test registers the server's adapted v2 op defs (the t7
// shells) for this package's HEAD-mode test fixtures only. Production stopped
// registering them at the tasks flip (F5-18 step 4b): core runs their native
// kinds, and HEAD's registry forwards an ID with no def to core. Each file's
// init() used to append its registrar in production; 4c deletes the defs and
// this file with them.

package server

import opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"

func init() {
	// ai_ops.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterAIAuthorReviewOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterAIAuthorMergeApplyOp(reg) })
	// ai_scan_apply_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterAIScanApplyOp(reg) })
	// aiscan_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterAIAuthorScanOp(reg) })
	// apply_when_scanned_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterApplyWhenScannedOp(reg) })
	// author_reclassify_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterAuthorReclassifyOp(reg) })
	// batch_apply_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterBatchApplyFromCacheOp(reg) })
	// batch_apply_refusal_reset_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterBatchApplyRefusalsResetOp(reg) })
	// batch_save_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterBatchSaveToFilesOp(reg) })
	// bulk_apply_preview.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterBulkApplyPreviewOp(reg) })
	// catalog_coverage_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error {
		return s.RegisterCatalogCoverageOp(reg)
	})
	// catalog_harvest_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error {
		return s.RegisterCatalogHarvestOp(reg)
	})
	// collection_refresh_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error {
		return s.RegisterCollectionRefreshOp(reg)
	})
	// diagnostics_ai_ops.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterDiagnosticsAIOp(reg) })
	// duplicates_ops.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterBookDedupScanOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterBookMergeOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterBookCombineOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterAuthorDedupScanOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterSeriesDedupScanOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterSeriesDedupOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterSeriesPruneOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterSeriesMergeOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterSeriesNormalizeOp(reg) })
	// entities_ops.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterAuthorMergeOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterResolveProductionAuthorOp(reg) })
	// folder_autoscan_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterFolderAutoScanOp(reg) })
	// identification_advance_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error {
		return s.RegisterIdentificationAdvanceOp(reg)
	})
	// itunes_ops.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterITunesImportOp(reg) })
	// library_ai_parse_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterLibraryAIParseOp(reg) })
	// library_core_ops.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterLibraryScanOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterLibraryImportOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterLibraryOrganizeOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterLibraryTranscodeOp(reg) })
	// library_size_refresh_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterLibrarySizeRefreshOp(reg) })
	// library_writeback_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterBulkWriteBackOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return reg.RegisterOp(s.pendingWriteBackDef()) })
	// metadata_candidate_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error {
		return s.RegisterMetadataCandidateFetchOp(reg)
	})
	// metadata_ops.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterBulkMetadataFetchOp(reg) })
	// openlibrary_ops.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterOLDownloadOp(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterOLImportOp(reg) })
	// purge_soft_deleted_op.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error {
		return s.RegisterPurgeSoftDeletedOp(reg)
	})
	// reconcile_ops.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterReconcileScanOpV2(reg) })
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterReconcileApplyOp(reg) })
	// scheduler_extra_ops.go (ExtraOpsRegistrar, internal/scheduler)
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error {
		return s.extraOpsRegistrar.RegisterMetadataUpgradeOp(reg)
	})
	// series_rename_ops.go
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterSeriesRenameOp(reg) })
}
