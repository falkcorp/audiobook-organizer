// file: web/src/modules/books/layout/operationsFeed.ts
// guid: 4e8d2b61-9a37-4c05-b1f8-d3a6c0e9f572

import { useMemo } from 'react';
import type { OperationsFeed, RunStatusModel } from '@mediacore/shell';
import { useOperationsStore } from '../../../stores/useOperationsStore';
import { isTerminal } from '../../../utils/operationPolling';
import { isSystemRow } from '../../../utils/systemRuns';

/**
 * The legacy operations store as the bell's feed, without the system runs
 * (utils/systemRuns.ts): integrations health, update checks, prunes and the
 * other activity-only housekeeping nobody started live on the Activity page's
 * System section instead. Module-level so the frame's `useFeed` keeps one
 * identity. F9-03 points the bell at the shell's store and deletes this.
 */
const NO_SYSTEM_RUNS: ReadonlySet<string> = new Set();

export function useBooksOperationsFeed(): OperationsFeed {
  const all = useBooksAllOperationsFeed();
  const systemIds = useOperationsStore((state) => state.systemRunIds) ?? NO_SYSTEM_RUNS;
  const grouped = useMemo(
    () =>
      systemIds.size === 0 ? all.grouped : all.grouped.filter((op) => !isSystemRow(op, systemIds)),
    [all.grouped, systemIds]
  );
  const raw = useMemo(
    () => (systemIds.size === 0 ? all.raw : all.raw.filter((op) => !systemIds.has(op.id))),
    [all.raw, systemIds]
  );
  return { ...all, grouped, raw };
}

/**
 * Every run in the window, system runs included: the Activity page's feed,
 * which sorts the system runs into their own section.
 */
export function useBooksAllOperationsFeed(): OperationsFeed {
  const grouped = useOperationsStore((state) => state.groupedOperations);
  const raw = useOperationsStore((state) => state.activeOperations);
  const alerts = useOperationsStore((state) => state.alertOperations);
  const loadError = useOperationsStore((state) => state.loadError);
  const reload = useOperationsStore((state) => state.loadFromServer);
  return { grouped, raw, alerts, loadError, reload };
}

/**
 * What the legacy operations API's statuses mean. isTerminal is the generated
 * isSettled (the strict terminal statuses plus every interrupted* status).
 */
export const booksRunStatus: RunStatusModel = {
  isTerminal,
  isQueued: (status) => status === 'queued',
  isSuccess: (status) => status === 'completed',
  isFailure: (status) => status === 'failed',
};
