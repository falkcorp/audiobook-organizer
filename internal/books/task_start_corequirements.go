// file: internal/books/task_start_corequirements.go
// guid: 6d8e2b47-1f93-4c05-a7e6-3b9d0c5f8a21

package books

import (
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// ABO's task-start co-requirement table (app.Options.TaskStartCoRequirements;
// design docs/plans/platform-core/task-start-app-corequirement-design.md
// v1.5.1, option (c), owner ruling 2026-11-28 "require both"). One row per
// kind the app can register: every books kind in taskLedgerKinds and every kind
// core can register (app.CoreTaskKinds). A floor (Need) is what HEAD's fresh
// start asked on top of the def's own permissions that the native Start does
// not name: HEAD's v2/v3 start routes asked scan.trigger (books:scan) of every
// def, and HEAD's Repairs lane asked library.edit_metadata (books:edit). A kind
// HEAD also let a settings.manage holder start (/tasks/:name/run) keeps that
// (None, reasonSettingsRoute), except the ten whose settings arm the owner
// dropped. A kind with a Schedule carries no floor (P7 row 11).
//
// TestTaskStartCoRequirements_DerivedFromHEAD re-derives every books row from
// HEAD's oracle (rbacreach/verdicts.json, the kind-rename map) and the
// registered definitions; run it with -update-start-floors to rewrite this
// file after a kind is added. Do not edit the rows by hand.

// Reviewed reasons for a None row.
const (
	reasonSettingsRoute         = "HEAD's settings-only start (POST /tasks/:name/run) admitted a settings.manage holder; Start names that expansion in full, and the ruling on items 20/24 does not reach this kind (ruling D3)."
	reasonStartCarriesHEAD      = "Start already names books:edit, HEAD's lane permission."
	reasonStartCarriesScan      = "Start already names books:scan, which HEAD's fresh start asked; a floor would add nothing."
	reasonOwnerRoute            = "Started only through its owner route, which carries HEAD's gate; a floor would narrow it."
	reasonNoHEADStart           = "No HEAD def or scheduler task maps to this kind, so HEAD had no fresh start to keep; Start is its whole gate."
	reasonScheduledResidueBooks = "Scheduled (an on-start boot op or a nightly file check), so P7 row 11 forbids a floor; HEAD's v2 start asked scan.trigger beside the definition's settings.manage, so the kind's own Start carries books:scan (taskkit.ScanStartKinds)."
	reasonDroppedArmScheduled   = "A dropped settings-arm kind (owner ruling on items 20/24) that declares a Schedule, so P7 row 11 forbids a floor; its own Start carries the scan arm, books:scan (taskkit.ScanStartKinds), and the kept button route is its RouteStarts arm."
	reasonCoreNotInClass        = "Core kind whose HEAD start asked nothing beyond Start (sizing 2026-11-28)."
	reasonCoreBackupScheduled   = "Core backup kind with a Schedule (F8-04a), so P7 row 11 forbids a floor; HEAD's backup routes asked settings.manage, which core cannot name, and its Start is core:system.manage."
	reasonCoreUpdaterCheck      = "Core updater check (F8-04b) with a Schedule, so P7 row 11 forbids a floor; HEAD's gin update check route asked settings.manage, which core cannot name, and its Start is core:system.manage. It never installs anything."
	reasonCoreUpdaterRoute      = "Core updater apply or rollback (F8-04b): Perms.OwnerRouteOnly, so it starts only through /api/core/v1/updater/apply or /rollback, whose core:admin and interactive-session gates are narrower than HEAD's settings.manage credential route; a floor would add nothing."
	reasonCoreBackupRoute       = "Core backup kind (F8-04a) HEAD never started on its own: prune ran inside HEAD's create, and stage-restore starts only through the restore route, whose owner and interactive gates carry HEAD's; a floor would add nothing."
	reasonCoreDiagnosticsPrune  = "Core diagnostics bundle retention (F8-04a) with a Schedule, so P7 row 11 forbids a floor; HEAD left its bundles in the temp directory and pruned none, so there is no HEAD start to keep."
	reasonCoreRelay             = "The events flip's outbox relay (F6-03): HEAD had no outbox, so there is no HEAD start to keep; the outbox nudger starts it and Start is its whole gate."
	reasonCoreIntegrations      = "A core kind of the integrations flip (F7-09) with no HEAD start of its own: HEAD probed health and recovered transfers in its own loops and rebuilt its index in-process, so there is no HEAD gate to keep; Start is its whole gate."
	reasonScheduledResidue      = "Scheduled, so no floor (P7 row 11); its Start lacks books:settings.manage, which HEAD's settings.manage gate carried, and core cannot name an app scope. Stands only while it has no route arm and no generic-route start (ruling R-b (ii), cell C30)."
)

var (
	floorScan         = rbac.AllOf("books:scan")
	floorEdit         = rbac.AllOf("books:edit")
	floorScanSettings = rbac.AllOf("books:scan", "books:settings.manage")
)

// taskStartCoRequirements is books.Options' TaskStartCoRequirements: set
// unconditionally (the flip on or off), since every row names a known kind
// either way and completeness then has only what is registered to cover.
func taskStartCoRequirements() []tasks.StartCoRequirement {
	return append(append(append([]tasks.StartCoRequirement(nil), coreStartCoRequirements...), booksStartCoRequirements...),
		append(derivedStartCoRequirements(), aiStartCoRequirements()...)...)
}

// reasonDerivedBuild is the None reason of books' derived-index build kinds.
const reasonDerivedBuild = "A derived-index build (F7-09): the kernel's step (3a) starts it as books' system actor whenever the index's record or Load owes a build, and HEAD ran the same work in-process at its start (the memdb warmup, the vector store hydrate) with no start route, so there is no HEAD gate to keep; Start (books:settings.manage) is its whole gate."

// derivedStartCoRequirements are the rows of the derived-index build kinds
// (derived_flip.go), none without the flip. They are kept apart from the
// generated books rows: the build kinds are not in the task lists HEAD's oracle
// derives those rows from.
func derivedStartCoRequirements() []tasks.StartCoRequirement {
	var out []tasks.StartCoRequirement
	for _, k := range derivedTaskLedger() {
		out = append(out, tasks.StartCoRequirement{Kind: k, None: reasonDerivedBuild})
	}
	return out
}

// coreStartCoRequirements are the rows of core's own kinds (design 8: class D
// census and release-holds floored, ruling D2; the rest None).
var coreStartCoRequirements = []tasks.StartCoRequirement{
	{Kind: "core.storage.census", Need: floorScanSettings},
	{Kind: "core.integrations.release-holds", Need: floorScanSettings},
	{Kind: "core.storage.compact", None: reasonCoreNotInClass},
	{Kind: "core.tasks.prune", None: reasonCoreNotInClass},
	{Kind: "core.log.journal.prune", None: reasonCoreNotInClass},
	{Kind: "core.ai.batch-poll", None: reasonScheduledResidue},
	{Kind: "core.diagnostics.export", None: reasonOwnerRoute},
	{Kind: "core.diagnostics.prune", None: reasonCoreDiagnosticsPrune},
	{Kind: "core.backup.create", None: reasonCoreBackupScheduled},
	{Kind: "core.backup.verify", None: reasonCoreBackupScheduled},
	{Kind: "core.backup.prune", None: reasonCoreBackupRoute},
	{Kind: "core.backup.stage-restore-from-point", None: reasonCoreBackupRoute},
	{Kind: "core.backup.stage-restore", None: reasonCoreBackupRoute},
	{Kind: "core.outbox.relay", None: reasonCoreRelay},
	{Kind: "core.integrations.health", None: reasonCoreIntegrations},
	{Kind: "core.library.transfer-recover", None: reasonCoreIntegrations},
	{Kind: "core.index.rebuild", None: reasonCoreIntegrations},
	{Kind: "core.updater.check", None: reasonCoreUpdaterCheck},
	{Kind: "core.updater.apply", None: reasonCoreUpdaterRoute},
	{Kind: "core.updater.rollback", None: reasonCoreUpdaterRoute},
}

// booksStartCoRequirements are the books.* rows, sorted by kind.
var booksStartCoRequirements = []tasks.StartCoRequirement{
	{Kind: "books.acoustid.backfill", None: reasonSettingsRoute},
	{Kind: "books.acoustid.fingerprint-duration-repair", Need: floorScan},
	{Kind: "books.acoustid.fingerprint-rescan", None: reasonStartCarriesScan},
	{Kind: "books.acoustid.lookup-online", None: reasonSettingsRoute},
	{Kind: "books.acoustid.lsh-backfill", Need: floorScan},
	{Kind: "books.acoustid.reset-all", None: reasonStartCarriesScan},
	{Kind: "books.acoustid.scan", None: reasonStartCarriesScan},
	{Kind: "books.acoustid.window-backfill", Need: floorScan},
	{Kind: "books.ai.author-merge-apply", Need: floorScan},
	{Kind: "books.ai.author-review", Need: floorScan},
	{Kind: "books.ai.author-scan", Need: floorScan},
	{Kind: "books.ai.author-scan-apply", Need: floorScan},
	{Kind: "books.catalog.coverage-report", Need: floorScan},
	{Kind: "books.catalog.harvest-authors", None: reasonSettingsRoute},
	{Kind: "books.collections.refresh-relative-dynamic", None: reasonDroppedArmScheduled},
	{Kind: "books.dedup.author-scan", None: reasonDroppedArmScheduled},
	{Kind: "books.dedup.auto-resolve", Need: floorScan},
	{Kind: "books.dedup.book-combine", Need: floorScan},
	{Kind: "books.dedup.book-merge", Need: floorScan},
	{Kind: "books.dedup.book-scan", Need: floorScan},
	{Kind: "books.dedup.book-signature-scan", Need: floorScan},
	{Kind: "books.dedup.bookfile-seg-drop", Need: floorScan},
	{Kind: "books.dedup.breakdown-backfill", Need: floorScan},
	{Kind: "books.dedup.build-candidate-status-index", Need: floorScan},
	{Kind: "books.dedup.build-isbn-index", Need: floorScan},
	{Kind: "books.dedup.calibrate-composite", Need: floorScan},
	{Kind: "books.dedup.calibrate-embedding-thresholds", Need: floorScan},
	{Kind: "books.dedup.candidate-merge", None: reasonNoHEADStart},
	{Kind: "books.dedup.check-book", Need: floorScan},
	{Kind: "books.dedup.cleanup-orphan-author-embeddings", Need: floorScan},
	{Kind: "books.dedup.cleanup-orphan-embeddings", Need: floorScan},
	{Kind: "books.dedup.dataset-backfill", Need: floorScan},
	{Kind: "books.dedup.drain-stale", Need: floorScan},
	{Kind: "books.dedup.emb-reencode", Need: floorScan},
	{Kind: "books.dedup.embed-async", Need: floorScan},
	{Kind: "books.dedup.embed-scan", None: reasonStartCarriesScan},
	{Kind: "books.dedup.full-scan", None: reasonStartCarriesScan},
	{Kind: "books.dedup.label-refinement", None: reasonSettingsRoute},
	{Kind: "books.dedup.llm-review", None: reasonStartCarriesScan},
	{Kind: "books.dedup.lsh-index-build", Need: floorScan},
	{Kind: "books.dedup.mine-gold-labels", Need: floorScan},
	{Kind: "books.dedup.narrator-merge", None: reasonNoHEADStart},
	{Kind: "books.dedup.publisher-merge", None: reasonNoHEADStart},
	{Kind: "books.dedup.purge-legacy-fp-candidates", Need: floorScan},
	{Kind: "books.dedup.purge-stale", None: reasonStartCarriesScan},
	{Kind: "books.dedup.quarantine-chapter-artifacts", Need: floorScan},
	{Kind: "books.dedup.rebuild-gold-labels", Need: floorScan},
	{Kind: "books.dedup.reembed-embeddings", Need: floorScan},
	{Kind: "books.dedup.rescore", Need: floorScan},
	{Kind: "books.dedup.rescore-labeled-examples", Need: floorScan},
	{Kind: "books.dedup.run-all", Need: floorScan},
	{Kind: "books.dedup.series-dedup", Need: floorScan},
	{Kind: "books.dedup.series-merge", Need: floorScan},
	{Kind: "books.dedup.series-normalize", None: reasonDroppedArmScheduled},
	{Kind: "books.dedup.series-prune", None: reasonDroppedArmScheduled},
	{Kind: "books.dedup.series-scan", Need: floorScan},
	{Kind: "books.dedup.split-book-bulk-merge", Need: floorScan},
	{Kind: "books.dedup.split-book-scan", None: reasonStartCarriesScan},
	{Kind: "books.dedup.window-index-build", Need: floorScan},
	{Kind: "books.deluge.centralize", Need: floorScan},
	{Kind: "books.deluge.link-backfill", Need: floorScan},
	{Kind: "books.deluge.path-update", Need: floorScan},
	{Kind: "books.deluge.protected-paths-sync", Need: floorScan},
	{Kind: "books.diagnostics.ai-analyze", Need: floorScan},
	{Kind: "books.entities.author-merge", Need: floorScan},
	{Kind: "books.entities.author-reclassify", Need: floorScan},
	{Kind: "books.entities.resolve-production-author", Need: floorScan},
	{Kind: "books.entities.series-rename", Need: floorScan},
	{Kind: "books.fix.authors", None: reasonStartCarriesScan},
	{Kind: "books.fix.duplicates", None: reasonStartCarriesScan},
	{Kind: "books.fix.files", None: reasonStartCarriesScan},
	{Kind: "books.fix.indexes", None: reasonStartCarriesScan},
	{Kind: "books.fix.metadata", None: reasonStartCarriesScan},
	{Kind: "books.fix.series", None: reasonStartCarriesScan},
	{Kind: "books.fix.titles", None: reasonStartCarriesScan},
	{Kind: "books.fix.versions", None: reasonStartCarriesScan},
	{Kind: "books.identification.advance", None: reasonSettingsRoute},
	{Kind: "books.itunes.clone-into-library", Need: floorScan},
	{Kind: "books.library.ai-parse", None: reasonStartCarriesScan},
	{Kind: "books.library.bulk-metadata-fetch", Need: floorScan},
	{Kind: "books.library.bulk-write-back", Need: floorScan},
	{Kind: "books.library.folder-auto-scan", None: reasonStartCarriesScan},
	{Kind: "books.library.import", None: reasonStartCarriesScan},
	{Kind: "books.library.organize", None: reasonStartCarriesScan},
	{Kind: "books.library.organize-when-scanned", Need: floorScan},
	{Kind: "books.library.purge-soft-deleted", Need: floorScan},
	{Kind: "books.library.scan", None: reasonStartCarriesScan},
	{Kind: "books.library.scan-full", None: reasonStartCarriesScan},
	{Kind: "books.library.scan-process", None: reasonNoHEADStart},
	{Kind: "books.library.size-refresh", None: reasonSettingsRoute},
	{Kind: "books.library.write-back-pending", None: reasonNoHEADStart},
	{Kind: "books.library.transcode", Need: floorScan},
	{Kind: "books.maintenance.activity-filter-index-backfill", None: reasonScheduledResidueBooks},
	{Kind: "books.maintenance.ai-dedup-batch", None: reasonSettingsRoute},
	{Kind: "books.maintenance.author-asin-backfill", None: reasonNoHEADStart},
	{Kind: "books.maintenance.author-books-legacy-retire", Need: floorScan},
	{Kind: "books.maintenance.author-conjunction-repair", Need: floorScan},
	{Kind: "books.maintenance.author-duplicate-merge", Need: floorScan},
	{Kind: "books.maintenance.author-id-repair", Need: floorScan},
	{Kind: "books.maintenance.author-path-link", Need: floorScan},
	{Kind: "books.maintenance.author-split-scan", None: reasonSettingsRoute},
	{Kind: "books.maintenance.author-strip-merge", Need: floorScan},
	{Kind: "books.maintenance.author-title-fragment-scan", Need: floorScan},
	{Kind: "books.maintenance.author-whitespace-collision-report", Need: floorScan},
	{Kind: "books.maintenance.authority-build", Need: floorScan},
	{Kind: "books.maintenance.auto-match-transcribed", Need: floorScan},
	{Kind: "books.maintenance.aux-store-compact", None: reasonNoHEADStart},
	{Kind: "books.maintenance.backfill-book-files", Need: floorScan},
	{Kind: "books.maintenance.backfill-file-hashes", None: reasonScheduledResidueBooks},
	{Kind: "books.maintenance.backfill-merge-undo-pointers", Need: floorScan},
	{Kind: "books.maintenance.backfill-metadata-source-hash", Need: floorScan},
	{Kind: "books.maintenance.backfill-sync-ids", Need: floorScan},
	{Kind: "books.maintenance.book-atpath-index-backfill", None: reasonScheduledResidueBooks},
	{Kind: "books.maintenance.book-atpath-index-verify", Need: floorScan},
	{Kind: "books.maintenance.book-hash-index-repair", None: reasonScheduledResidueBooks},
	{Kind: "books.maintenance.book-shape-report", Need: floorScan},
	{Kind: "books.maintenance.bookfile-acoustid-index-repair", Need: floorScan},
	{Kind: "books.maintenance.booksig-recovery-audit", Need: floorScan},
	{Kind: "books.maintenance.booksig-sidecar-migrate", Need: floorScan},
	{Kind: "books.maintenance.build-folder-book-files", Need: floorScan},
	{Kind: "books.maintenance.bulk-deluge-import", Need: floorScan},
	{Kind: "books.maintenance.bulk-write-back", Need: floorScan},
	{Kind: "books.maintenance.chapters-backfill", Need: floorScan},
	{Kind: "books.maintenance.chapters-provider", None: reasonNoHEADStart},
	{Kind: "books.maintenance.chapters-verify", Need: floorScan},
	{Kind: "books.maintenance.cleanup-activity-log", None: reasonSettingsRoute},
	{Kind: "books.maintenance.cleanup-empty-folders", Need: floorScan},
	{Kind: "books.maintenance.cleanup-old-backups", None: reasonSettingsRoute},
	{Kind: "books.maintenance.cleanup-organize-mess", Need: floorScan},
	{Kind: "books.maintenance.cleanup-series", Need: floorScan},
	{Kind: "books.maintenance.clear-apply-rename-failures", Need: floorScan},
	{Kind: "books.maintenance.combine-journal-check", Need: floorScan},
	{Kind: "books.maintenance.compact-activity-log", Need: floorScan},
	{Kind: "books.maintenance.cover-text-read", Need: floorScan},
	{Kind: "books.maintenance.credit-census", Need: floorScan},
	{Kind: "books.maintenance.credits-backfill", Need: floorScan},
	{Kind: "books.maintenance.dedup-books", Need: floorScan},
	{Kind: "books.maintenance.dedup-exact-triage", Need: floorScan},
	{Kind: "books.maintenance.dedupe-book-file-rows", Need: floorScan},
	{Kind: "books.maintenance.duration-backfill", Need: floorScan},
	{Kind: "books.maintenance.enrich-book-files", Need: floorScan},
	{Kind: "books.maintenance.external-id-backfill", None: reasonScheduledResidueBooks},
	{Kind: "books.maintenance.extract-wav-clips", Need: floorScan},
	{Kind: "books.maintenance.extract-wav-clips.batch", Need: floorScan},
	{Kind: "books.maintenance.file-integrity-check", None: reasonSettingsRoute},
	{Kind: "books.maintenance.file-provenance-capture", Need: floorScan},
	{Kind: "books.maintenance.file-provenance-export", Need: floorScan},
	{Kind: "books.maintenance.filepath-collision-report", Need: floorScan},
	{Kind: "books.maintenance.fix-author-narrator-swap", Need: floorScan},
	{Kind: "books.maintenance.fix-file-modes", Need: floorScan},
	{Kind: "books.maintenance.fix-read-by-narrator", Need: floorScan},
	{Kind: "books.maintenance.fix-version-groups", Need: floorScan},
	{Kind: "books.maintenance.folder-cover-backfill", Need: floorScan},
	{Kind: "books.maintenance.fs-regroup-xml", Need: floorScan},
	{Kind: "books.maintenance.ident-index-rebuild", Need: floorScan},
	{Kind: "books.maintenance.intro-migrate-single-file", Need: floorScan},
	{Kind: "books.maintenance.intro-migrate-single-file.batch", Need: floorScan},
	{Kind: "books.maintenance.library-optimize", Need: floorScan},
	{Kind: "books.maintenance.malformed-m4b-remux", None: reasonScheduledResidueBooks},
	{Kind: "books.maintenance.malformed-m4b-transcode", None: reasonScheduledResidueBooks},
	{Kind: "books.maintenance.mark-missing-files", None: reasonScheduledResidueBooks},
	{Kind: "books.maintenance.merge-chapter-groups", Need: floorScan},
	{Kind: "books.maintenance.merge-same-path-dupes", Need: floorScan},
	{Kind: "books.maintenance.metadata-cache-reap", Need: floorScan},
	{Kind: "books.maintenance.metadata-refresh", None: reasonSettingsRoute},
	{Kind: "books.maintenance.missing-file-audit", Need: floorScan},
	{Kind: "books.maintenance.missing-file-repair", Need: floorScan},
	{Kind: "books.maintenance.missing-file-repoint", Need: floorScan},
	{Kind: "books.maintenance.move-book-file-rows", Need: floorScan},
	{Kind: "books.maintenance.movement-atom-cleanup", None: reasonScheduledResidueBooks},
	{Kind: "books.maintenance.name-identifiers-backfill", Need: floorScan},
	{Kind: "books.maintenance.nightly-compact-activity-log", None: reasonSettingsRoute},
	{Kind: "books.maintenance.normalize-primary-flags", Need: floorScan},
	{Kind: "books.maintenance.opchange-book-index-rebuild", None: reasonScheduledResidueBooks},
	{Kind: "books.maintenance.orphan-book-files-cleanup", None: reasonSettingsRoute},
	{Kind: "books.maintenance.orphan-book-files-repoint-plan", Need: floorScan},
	{Kind: "books.maintenance.probe-directory-books", Need: floorScan},
	{Kind: "books.maintenance.prune-ai-journal", None: reasonSettingsRoute},
	{Kind: "books.maintenance.prune-book-snapshots", Need: floorScan},
	{Kind: "books.maintenance.purge-deleted", None: reasonSettingsRoute},
	{Kind: "books.maintenance.purge-empty-authors", Need: floorScan},
	{Kind: "books.maintenance.purge-empty-narrators", Need: floorScan},
	{Kind: "books.maintenance.purge-unknown-author-duplicates", Need: floorScan},
	{Kind: "books.maintenance.recompact-activity-digests", Need: floorScan},
	{Kind: "books.maintenance.recompute-book-aggregates", Need: floorScan},
	{Kind: "books.maintenance.recover-missing-files", Need: floorScan},
	{Kind: "books.maintenance.refetch-missing-authors", Need: floorScan},
	{Kind: "books.maintenance.regroup-shattered-ai", Need: floorScan},
	{Kind: "books.maintenance.relink-unlinked-books", Need: floorScan},
	{Kind: "books.maintenance.repair-library-state", Need: floorScan},
	{Kind: "books.maintenance.repair-merged-user-state", Need: floorScan},
	{Kind: "books.maintenance.repair-transcribe-status", Need: floorScan},
	{Kind: "books.maintenance.reparse-file-intros", Need: floorScan},
	{Kind: "books.maintenance.repoint-book-file-rows", Need: floorScan},
	{Kind: "books.maintenance.repoint-missing-to-folder-audio", Need: floorScan},
	{Kind: "books.maintenance.repoint-unrecorded-renames", Need: floorScan},
	{Kind: "books.maintenance.repoint-version-primary", Need: floorScan},
	{Kind: "books.maintenance.reports-prune", None: reasonSettingsRoute},
	{Kind: "books.maintenance.resolve-production-authors", None: reasonSettingsRoute},
	{Kind: "books.maintenance.retention-and-hygiene", Need: floorScan},
	{Kind: "books.maintenance.revert-metadata-fetch", Need: floorScan},
	{Kind: "books.maintenance.review-hold-payload-check", None: reasonNoHEADStart},
	{Kind: "books.maintenance.review-status-index-repair", Need: floorScan},
	{Kind: "books.maintenance.rewrite-path-prefix", Need: floorScan},
	{Kind: "books.maintenance.scan-chapter-groups", Need: floorScan},
	{Kind: "books.maintenance.scan-composer-tags", Need: floorScan},
	{Kind: "books.maintenance.scan-duplicate-files", Need: floorScan},
	{Kind: "books.maintenance.scan-duration-mismatch", Need: floorScan},
	{Kind: "books.maintenance.scan-metadata-hash-dups", Need: floorScan},
	{Kind: "books.maintenance.series-denumber", Need: floorScan},
	{Kind: "books.maintenance.series-phantom-repair", Need: floorScan},
	{Kind: "books.maintenance.split-joined-narrators", Need: floorScan},
	{Kind: "books.maintenance.sweep-pebble-metrics-ttl", Need: floorScan},
	{Kind: "books.maintenance.tag-backfill", Need: floorScan},
	{Kind: "books.maintenance.temp-file-cleanup", None: reasonSettingsRoute},
	{Kind: "books.maintenance.title-backfill", Need: floorScan},
	{Kind: "books.maintenance.title-repair", Need: floorScan},
	{Kind: "books.maintenance.tombstone-cleanup", None: reasonSettingsRoute},
	{Kind: "books.maintenance.transcode-temp-cleanup", None: reasonSettingsRoute},
	{Kind: "books.maintenance.transcribe-book-intros", Need: floorScan},
	{Kind: "books.maintenance.transcribe-file-intros", Need: floorScan},
	{Kind: "books.maintenance.transcribe-file-intros.batch", Need: floorScan},
	{Kind: "books.maintenance.trash-cleanup", None: reasonSettingsRoute},
	{Kind: "books.maintenance.unknown-author-audit", Need: floorScan},
	{Kind: "books.maintenance.user-merge", None: reasonOwnerRoute},
	{Kind: "books.maintenance.version-group-primary-repair", Need: floorScan},
	{Kind: "books.maintenance.version-group-primary-report", Need: floorScan},
	{Kind: "books.metadata.apply-when-scanned", Need: floorScan},
	{Kind: "books.metadata.batch-apply-cached", Need: floorScan},
	{Kind: "books.metadata.batch-apply-refusals-reset", Need: floorScan},
	{Kind: "books.metadata.batch-save", Need: floorScan},
	{Kind: "books.metadata.bulk-apply-preview", None: reasonStartCarriesScan},
	{Kind: "books.metadata.candidate-fetch", None: reasonDroppedArmScheduled},
	{Kind: "books.metadata.stale-refetch", None: reasonNoHEADStart},
	{Kind: "books.metadata.new-book-fill", None: reasonNoHEADStart},
	{Kind: "books.metafetch.asin-backfill", None: reasonSettingsRoute},
	{Kind: "books.metafetch.asin-backfill-books", None: reasonNoHEADStart},
	{Kind: "books.metafetch.calibrate-scoring", Need: floorScan},
	{Kind: "books.metafetch.audible-fill", None: reasonNoHEADStart},
	{Kind: "books.metafetch.description-backfill", None: reasonNoHEADStart},
	{Kind: "books.metafetch.genre-backfill", None: reasonNoHEADStart},
	{Kind: "books.metafetch.explicit-backfill", None: reasonNoHEADStart},
	{Kind: "books.metafetch.pcache-sweep", Need: floorScan},
	{Kind: "books.openlibrary.download", Need: floorScan},
	{Kind: "books.openlibrary.import", Need: floorScan},
	{Kind: "books.operations.revert", None: reasonNoHEADStart},
	{Kind: "books.reconcile.apply", Need: floorScan},
	{Kind: "books.reconcile.scan", None: reasonStartCarriesScan},
	{Kind: "books.repairs.consolidation-leftovers", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.dedup.series-prune", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.duplicate-copies", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.folder-books", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.fragment-consolidation", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.added-at-from-source", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.audible-read-status", Need: floorEdit},
	{Kind: "books.repairs.maintenance.author-named-series", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.auto-filled-status", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.book-folder-size", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.book-path", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.hidden-copies", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.import-library-state", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.late-files", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.link-copies", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.merge-cleanup", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.missing-series", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.outdated-file-names", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.owner-ratings", Need: floorEdit},
	{Kind: "books.repairs.maintenance.partial-download-copies", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.refetch-lost-candidates", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.relink-pre-fix-imports", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.repair-combined-author-credits", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.repair-junk-authors", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.repair-junk-titles", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.repair-swapped-title-author", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.reparse-folder-names", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.resolve-author-conflicts", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.scan-title-revert", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.stale-merge-marks", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.tag-franchise", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.version-twin-metadata", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.maintenance.wrong-file-hashes", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.master-list-import", Need: floorEdit},
	{Kind: "books.repairs.reconcile.missing-files", Need: floorEdit},
	{Kind: "books.repairs.retired-versions", None: reasonStartCarriesHEAD},
	{Kind: "books.repairs.version-group-primary-repair", None: reasonStartCarriesHEAD},
	{Kind: "books.scheduler.metadata-upgrade", None: reasonSettingsRoute},
}
