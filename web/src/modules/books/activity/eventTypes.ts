// file: web/src/modules/books/activity/eventTypes.ts
// guid: 7d2a9e5c-6b18-4f43-8a01-c9e4b3d7f265

import { operationDisplayName } from '../../../components/layout/operationsFormat';
import { defIdForRun } from '../../../services/coreTasks';

/**
 * What the Activity page's Type filter offers and what `?type=` accepts: the types the
 * server really writes. An entry is one of the literal types in LITERAL_LABELS, or a
 * line of a job, whose type is the job's kind (internal/activity/task_log_mirror.go).
 * Jobs are listed by def id; GET /activity matches every name a job has had.
 */
const LITERAL_LABELS: Readonly<Record<string, string>> = {
  scan: 'Book found by a scan', // serverScanHooks.OnBookScanned
  metadata_apply: 'Metadata changed', // metafetch
  tag_write: 'Tags written', // metafetch
  rename: 'File renamed', // metafetch
  ai_book_edit: 'Edited by an AI app', // activity.TypeAIBookEdit
  system: 'Server message', // activity.Writer
};

export const ACTIVITY_EVENT_TYPES: readonly string[] = [
  ...Object.keys(LITERAL_LABELS),
  'library.scan',
  'library.import',
  'library.organize',
  'library.bulk-write-back',
  'metadata.candidate-fetch',
  'metadata.batch-apply-cached',
  'dedup.full-scan',
  'entities.author-merge',
];

/** The name of an entry type, for the filter and the entry's own chip. */
export function activityTypeLabel(type: string): string {
  return (
    LITERAL_LABELS[type] ??
    (type.includes('.')
      ? operationDisplayName({ type, def_id: defIdForRun(type) })
      : type.replace(/_/g, ' '))
  );
}
