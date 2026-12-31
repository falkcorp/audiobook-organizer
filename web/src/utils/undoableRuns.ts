// file: web/src/utils/undoableRuns.ts
// guid: d4465b12-120e-4497-bc4f-b6cb91762d24

import { defIdForRun } from '../services/coreTasks';

/**
 * The jobs whose changes are journaled so POST /operations/:id/revert can take them
 * back. Offering Undo is only the first step: the server's preflight still decides,
 * per run, whether anything is left to restore.
 */
const UNDOABLE_DEFS: ReadonlySet<string> = new Set([
  'library.organize',
  'entities.author-merge',
  'entities.author-reclassify',
  'entities.series-rename',
  'ai.author-scan-apply',
]);

/** `name` is a job's def id or its core kind (the activity log records the kind). */
export const isUndoableRun = (name: string | undefined): boolean =>
  !!name && UNDOABLE_DEFS.has(defIdForRun(name));
