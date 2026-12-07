// file: internal/plugins/maintenance/plugin.go
// version: 1.94.4
// guid: b2c3d4e5-f6a7-8901-bcde-123456789012
// last-edited: 2026-12-07

package maintenance

import (
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// Plugin is the UOS maintenance plugin. It holds a reference to a ServerDeps
// implementation (provided by *server.Server at startup) so that Run functions
// can call server methods without an import cycle.
type Plugin struct {
	deps ServerDeps
	// standDownWait tunes how an apply waits for the library scan to stand
	// down (repairs.AcquireStandDownWaiting). Zero means the defaults; tests
	// set an immediate Sleep.
	standDownWait repairs.WaitOptions
	// reflinkFile clones one file for the ops that clone outside the organize
	// service (itunes-clone-into-library's "mixed" kind). Nil means
	// fileops.Reflink, the only value production ever uses. It is a field so
	// tests can exercise the op's bookkeeping and rollback on a filesystem that
	// cannot clone (GitHub's runners) and can force a clone failure.
	reflinkFile func(src, dst string) error
	// itunesLibraryPaths names the iTunes libraries the stale-itunes-path
	// fixer reads: the one the app imports from and the write-back .itl.
	// Nil means config.Snapshot().ITunes (LibraryReadPath, LibraryITLPath),
	// the only value production uses; tests point it at fixture files.
	itunesLibraryPaths func() (read, write string)
	// ownerEmail is the configured owner_email an owner grant is re-checked
	// against when repairs.apply redeems it. Nil means
	// config.Snapshot().OwnerEmail, the only value production uses; tests
	// set it rather than the process-wide config.
	ownerEmail func() string

	repairsOnce sync.Once
	repairsReg  *repairs.Registry
}

// Repairs returns the fixers this plugin offers in the Repairs lane of
// /review, built once. The repairs.plan / repairs.apply ops and the
// /api/v1/repairs handlers read the same registry.
func (p *Plugin) Repairs() *repairs.Registry {
	p.repairsOnce.Do(func() {
		p.repairsReg = repairs.NewRegistry()
		for _, fx := range []repairs.Fixer{newVGPrimaryFixer(p), newFragmentFixer(p)} {
			if err := p.repairsReg.Register(fx); err != nil {
				logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
			}
		}
		if err := p.repairsReg.Register(newJunkTitleFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newReparseFolderNamesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newJunkAuthorFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newFolderBooksFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newDuplicateCopiesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newMergeCleanupFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newSwappedTitleAuthorFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newCombinedAuthorFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newTagFranchiseFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newAudibleReadStatusFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newLostCandidatesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newAutoFilledStatusFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newAddedAtBackfillFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newConsolidationLeftoversFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newAuthorNamedSeriesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newScanTitleRevertFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newVersionTwinFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newStaleITunesPathFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newRelinkPreFixFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newSeriesPruneFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newReconcileFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newRetiredVersionsFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newMasterListImportFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newImportStateFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newPartialCopiesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
	})
	return p.repairsReg
}

// New constructs a maintenance Plugin. deps must not be nil.
func New(deps ServerDeps) *Plugin {
	return &Plugin{deps: deps}
}

// ID implements sdk.Plugin.
func (p *Plugin) ID() string { return "maintenance" }

// Name implements sdk.Plugin.
func (p *Plugin) Name() string { return "Maintenance" }

// Version implements sdk.Plugin.
func (p *Plugin) Version() string { return "1.0.0" }

// Register registers all maintenance OperationDefs with a HEAD registry.
// Production never calls it since the tasks flip (F5-18 step 4b): core runs
// each def's native kind. internal/server's HEAD-mode test fixtures do,
// until step 4c deletes them, this and the defs with HEAD's registry.
func (p *Plugin) Register(r sdk.Registry) error {
	defs := []sdk.OperationDef{
		// --- cleanup ---
		p.repairLibraryStateDef(),
		p.purgeDeletedDef(),
		p.tombstoneCleanupDef(),
		p.tempFileCleanupDef(),
		p.reportsPruneDef(),
		p.transcodeTempCleanupDef(),
		p.cleanupActivityLogDef(),
		p.compactActivityLogDef(),
		p.nightlyCompactActivityLogDef(),
		p.recompactActivityDigestsDef(),
		p.activityFilterIndexBackfillDef(),
		p.purgeOldLogsDef(),
		p.pruneAIJournalDef(),
		p.cleanupOldBackupsDef(),
		p.trashCleanupDef(),
		p.orphanBookFilesCleanupDef(),
		p.orphanBookFilesRepointPlanDef(),
		p.dedupeBookFileRowsDef(),
		// maintenance.repair-junk-titles is now the Repairs-lane fixer of the
		// same id (junk_title_fixer.go).
		p.seriesDenumberDef(),
		p.seriesPhantomRepairDef(),
		p.integrityCheckDef(),
		p.itunesPlaylistImportDef(),

		// --- database ---
		p.dbOptimizeDef(),
		p.dbCensusExactDef(),

		// --- version groups ---
		// version-group-primary-report is REPORT ONLY (read capability, no
		// schedule): it counts version groups with more than one effective
		// primary (VG-DOUBLE-PRIMARY) and changes nothing.
		p.versionGroupPrimaryReportDef(),
		// version-group-primary-repair fixes zero- and double-primary groups
		// with versionprimary's rule. Dry run by default; apply needs
		// explicit group_ids and pauses a running library.scan through the
		// scan stand-down (waiting until it parks) instead of refusing.
		p.versionGroupPrimaryRepairDef(),
		p.itunesCloneIntoLibraryDef(),

		// --- users ---
		// user-merge is the admin merge-user tool (internal/usermerge): preview by
		// default, live only with a grant minted by the Users page's merge routes.
		p.userMergeDef(),

		// --- author/series ---
		// authority-build builds the ref_* authority lists (dry run by default;
		// an apply writes ref_* keys only, never owner overrides).
		p.authorityBuildDef(),
		p.authorSplitScanDef(),
		// author-title-fragment-scan is REPORT ONLY (read capability, no
		// schedule): it enumerates title-fragment author rows and changes nothing.
		p.authorTitleFragmentScanDef(),
		// author-whitespace-collision-report is REPORT ONLY (read capability, no
		// schedule): it lists author rows that collide once NormalizeAuthor
		// collapses internal whitespace, and changes nothing.
		p.authorWhitespaceCollisionReportDef(),
		// credit-census is READ ONLY (read capability, no schedule): it counts
		// every disagreement between the flat author/narrator fields and the
		// credit lists, with each class's book ids in the result. Gate for the
		// credits backfill (docs/plans/2026-10-04-author-narrator-credit-lists-audit.md).
		p.creditCensusDef(),
		// credits-backfill is DRY RUN by default (write capability): it fills
		// and repairs the credit lists from the flat author/narrator fields,
		// journaled per book for undo (plan PR 3, same document).
		p.creditsBackfillDef(),
		// author-conjunction-repair is NOT reachable from author-split-scan:
		// SplitCompositeAuthorName("& Conrad Westmaas") returns nil (no
		// delimiter, three words), so the split scan skips these rows entirely.
		p.authorConjunctionRepairDef(),
		// author-duplicate-merge is the OPERATOR-DRIVEN twin of the two ops above:
		// it merges only the author names it is explicitly handed, so it can never
		// launder a book-title row into a plausible-looking author the way an
		// automatic "these two look like the same person" classifier would.
		p.authorDuplicateMergeDef(),
		p.authorIDRepairDef(),
		// author-path-link fills the NIL scalars author-id-repair counts and
		// deliberately leaves alone, from the path the book is already filed under.
		p.authorPathLinkDef(),
		p.purgeEmptyAuthorsDef(),
		// purge-empty-narrators is the narrator twin, but with two guards the
		// author op lacks: a per-narrator link re-check immediately before each
		// delete, and the scan stand-down on apply.
		p.purgeEmptyNarratorsDef(),
		p.splitJoinedNarratorsDef(),
		p.authorStripMergeDef(),
		p.missingFileAuditDef(),
		// book_atpath: index: read-only verify + rollback-runbook rebuild.
		p.bookAtPathIndexVerifyDef(),
		p.bookAtPathIndexBackfillDef(),
		// opchange_by_book: index: rollback-runbook rebuild.
		p.opChangeBookIndexRebuildDef(),
		// book:hash:/originalhash:/organizedhash: indexes: check + repair.
		p.bookHashIndexRepairDef(),
		// book_file_acoustid: index: delete the keys no row holds a segment for.
		p.bookFileAcoustIDIndexRepairDef(),
		// author_books_legacy: rows: retire the family no build reads (F5-18j),
		// refusing while a book's AuthorID is not in its credit list.
		p.authorBooksLegacyRetireDef(),
		// combine-journal rows the purge's undo hold cannot decode: read-only list.
		p.combineJournalCheckDef(),
		p.identIndexRebuildDef(),
		p.missingFileRepairDef(),
		p.missingFileRepointDef(),
		// repoint-missing-to-folder-audio: the folder-content complement of
		// missing-file-repoint (a row whose chapter file was consolidated into one
		// file in the same folder). Dry run by default; never deletes a row.
		p.repointMissingToFolderAudioDef(),
		// move-book-file-rows: hand-picked row -> book reassignment for rows
		// attached to the wrong primary. Dry run by default; never deletes.
		p.moveBookFileRowsDef(),
		// repoint-book-file-rows: hand-picked MISSING row -> unowned on-disk
		// file, gated on size/hash. Dry run by default; never deletes.
		p.repointBookFileRowsDef(),
		// rewrite-path-prefix is the repoint op's complement: repoint repairs a
		// row whose bytes moved WITHIN its own recorded directory, which is the
		// only shape it can derive. A renamed PARENT directory is invisible to it
		// (every row under it lands in "no-candidate-bytes"), and a library scan
		// — the other thing that re-discovers paths — is banned here, so this op
		// is the only route back from a folder rename.
		p.rewritePathPrefixDef(),
		// filepath-collision-report is a standing library-health check, decoupled
		// from the missing-file-audit/repair/repoint trio above: it answers
		// whether Book.FilePath is safe to trust as an identity signal at all,
		// which any future write path touching Book.FilePath must re-check first.
		p.filePathCollisionReportDef(),
		// book-shape-report is the report-only classifier for the oversized-book
		// and same-path split shapes measured on 2026-09-19. No existing op covers
		// them, and three of the shapes it names must NOT be merged -- so it
		// classifies and recommends, and has no apply mode at all.
		p.bookShapeReportDef(),
		// unknown-author-audit is the report-only census of books already filed
		// under an "Unknown Author" directory -- the backlog the HasResolvedAuthor
		// rename gate cannot reach because it only stops NEW placeholder paths.
		p.unknownAuthorAuditDef(),
		// mark-missing-files is the WRITER for the book_file.Missing flag that the
		// dashboard's BrokenFiles counter now reads. missing-file-audit measures the
		// same disk truth but is read-only; this op persists it so the counter is
		// accurate without a full stat sweep on every stats refresh.
		p.markMissingFilesDef(),
		// recover-missing-files is missing-file-repoint's COMPLEMENT: repoint recovers a
		// missing row when it can DERIVE the new path from the old one's shape; this op
		// recovers the residue by matching the row's recorded FileSize to an unclaimed
		// file anywhere in the tree. Run repoint FIRST — its fixes drop out of this op's
		// population automatically. In-tree repoint + outside/nowhere census (Branch A+C);
		// reflink from a source dir (Branch B) is a separate follow-up op.
		p.recoverMissingFilesDef(),
		p.mergeSamePathDupesDef(),
		p.metadataCacheReapDef(),
		p.fileProvenanceCaptureDef(),
		p.fileProvenanceExportDef(),
		p.reviewStatusIndexRepairDef(),
		p.resolveProductionAuthorsDef(),

		// --- metadata ---
		p.metadataRefreshDef(),
		p.autoMatchTranscribedDef(),

		// --- dedup ---
		p.aiDedupBatchDef(),
		p.dedupExactTriageDef(),

		// --- write-back ---
		p.bulkWriteBackDef(),

		// --- reconcile ---
		// The scan itself is reconcile.scan (internal/server/reconcile_ops.go);
		// maintenance.reconcile-scan was merged into it (04-P14c; alias dropped
		// 2026-10-31).
		// relink-unlinked-books is reconcile.scan's COMPLEMENT: that op flags a
		// book only when os.Stat on its path FAILS, this one flags books whose
		// path resolves fine but which own zero book_file rows (17,149 of 44,886
		// on 2026-08-05). Neither can see the other's population.
		p.relinkUnlinkedBooksDef(),
		// probe-directory-books is relink's TIER-2 escalation, not a rival: relink
		// classifies 44,887 books on a one-stat budget and must pass nil durations,
		// which leaves ClassifyDir's series guard inert and parks every multi-file
		// folder (1,019 of them). This op re-runs the same classifier over just
		// that flagged set with real ffprobe durations filled in.
		p.probeDirectoryBooksDef(),
		// build-folder-book-files builds rows for rowless books ABS lists from
		// their folder, without the classifier gate probe-directory-books applies.
		p.buildFolderBookFilesDef(),
		p.chaptersBackfillDef(),
		// chapters-verify is chapters-backfill's CHECK: it hears the narration at each
		// stored boundary and records a verdict. It writes no chapter (step C2 of the
		// chapters plan; C3 acts on a verdict).
		p.chaptersVerifyDef(),
		p.itunesHealDef(),
		p.introTranscribeDef(),
		p.fileIntroTranscribeDef(),
		p.reparseFileIntrosDef(),
		p.nameIdentifiersBackfillDef(),
		p.repairTranscribeStatusDef(),
		p.clearApplyRenameFailuresDef(),
		p.throttleResetDef(),
		p.repairMergedUserStateDef(),
		p.repointUnrecordedRenamesDef(),
		p.introMigrateSingleFileDef(),
		p.extractWAVClipsDef(),

		// --- title cleanup ---
		p.titleBackfillDef(),
		p.titleRepairDef(),

		// --- duration repair: ONE op (absorbed duration-reextract and
		// purge-millisecond-durations, 2026-09-21) ---
		p.durationBackfillDef(),

		// --- booksig/description recovery audit (STOR-1/STOR-2, read-only dry-run) ---
		p.bookSigRecoveryAuditDef(),

		// --- iTunes re-group heal (CONS-FRAG) ---
		p.itunesRegroupDef(),

		// --- filesystem shattered-book heal (tag-anchored) ---
		p.fsRegroupXMLDef(),

		// --- shattered-book regroup (dry-run, review-queue producer; PR-B1) ---
		p.regroupShatteredAIDef(),

		// --- lossless tag backfill for existing rows ---
		p.tagBackfillDef(),

		// --- covers: folder images and vision-read cover text ---
		p.folderCoverBackfillDef(),
		p.coverTextReadDef(),

		// --- one-shot startup backfills ---
		p.externalIDBackfillDef(),
		p.movementAtomCleanupDef(),
		p.malformedM4BRemuxDef(),
		p.malformedM4BTranscodeDef(),

		// --- optimize sweep ---
		p.optimizeDef(),

		// --- storage migrations ---
		p.bookSigSidecarMigrateDef(),
	}
	for _, d := range defs {
		if err := r.RegisterOp(d); err != nil {
			return err
		}
	}
	return nil
}
