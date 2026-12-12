// file: web/src/mobile/ops.ts
// guid: 0b6f3c2a-7d41-4e8a-9c15-2f8e6a4d7b90
//
// Pure helpers for the mobile Tasks screen.

import type { OperationV2 } from '../services/api';

/** sortOps puts running and queued work first, then newest first. */
export function sortOps(ops: OperationV2[]): OperationV2[] {
  const active = (o: OperationV2) => (o.status === 'running' ? 0 : o.status === 'queued' ? 1 : 2);
  const when = (o: OperationV2) => o.completed_at ?? o.started_at ?? o.queued_at;
  return [...ops].sort((a, b) => active(a) - active(b) || when(b).localeCompare(when(a)));
}
