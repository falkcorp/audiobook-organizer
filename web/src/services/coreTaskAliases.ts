// file: web/src/services/coreTaskAliases.ts
// version: 1.0.0
// guid: 7fe0f80a-f577-4dbe-99b7-dbf4ef9d7f9a
// last-edited: 2026-12-06

// The rule-3 aliases of internal/books/cutover/kindrename/map_gen.go (05-tasks
// 5T.8.2), split out of coreTasks.ts so the op-ID alias guard
// (internal/server TestOpIDs_CodeNeverNamesAnAlias) can exempt this one file by
// path, as it exempts kindrename: a run row, link or stored id from before the
// rename can still name a former def id, which is input from outside the build.
// Keep it equal to map_gen.go's alias rows.

/** A former def id and the kind its canonical id maps to. */
export const ALIAS_KIND_OF_DEF: Readonly<Record<string, string>> = {
  'library.optimize': 'books.maintenance.library-optimize',
  'maintenance.dedup-llm-review': 'books.dedup.llm-review',
  'maintenance.itunes-clone-into-library': 'books.itunes.clone-into-library',
  'maintenance.itunes-heal': 'books.itunes.heal',
  'maintenance.itunes-playlist-import': 'books.itunes.playlist-import',
  'maintenance.itunes-regroup': 'books.itunes.regroup',
  'maintenance.metadata-upgrade': 'books.scheduler.metadata-upgrade',
  'maintenance.series-normalize': 'books.dedup.series-normalize',
  'maintenance.series-prune': 'books.dedup.series-prune',
  'scheduler.author-split-scan': 'books.maintenance.author-split-scan',
  'scheduler.cleanup-old-backups': 'books.maintenance.cleanup-old-backups',
  'scheduler.db-optimize': 'core.storage.compact',
  'scheduler.dedup-llm-review': 'books.dedup.llm-review',
  'scheduler.metadata-refresh': 'books.maintenance.metadata-refresh',
  'scheduler.purge-deleted': 'books.maintenance.purge-deleted',
  'scheduler.resolve-production-authors': 'books.maintenance.resolve-production-authors',
  'scheduler.temp-file-cleanup': 'books.maintenance.temp-file-cleanup',
  'scheduler.tombstone-cleanup': 'books.maintenance.tombstone-cleanup',
  'scheduler.trash-cleanup': 'books.maintenance.trash-cleanup',
};
