// file: web/src/modules/books/activity/useActivityFeed.ts
// guid: a8f3c6e1-2d59-4b70-9e84-1c7d5a0b3f92

import { useCallback } from 'react';
import type {
  ActivityOpRow,
  ActivityOpsFeed,
} from '../../../components/activity/activityFrameTypes';
import { isSystemRow } from '../../../utils/systemRuns';
import { useOperationsStore } from '../../../stores/useOperationsStore';
import { useBooksAllOperationsFeed } from '../layout/operationsFeed';

/**
 * The legacy operations store as the Activity page's feed: every run in the
 * window (the grouped and raw windows, the load error, the reload; system runs
 * included, unlike the bell) plus what only the page reads: the running subset,
 * the latest log line and which runs are system runs. Read through selectors,
 * never getState, and module-level so the frame's `useFeed` keeps one identity.
 * F9-03 points the page at the shell's store and deletes this.
 */
export function useBooksActivityFeed(): ActivityOpsFeed {
  const { grouped, raw, loadError, reload } = useBooksAllOperationsFeed();
  const systemIds = useOperationsStore((state) => state.systemRunIds);
  const live = useOperationsStore((state) => state.liveOperations);
  const latestLogEvent = useOperationsStore((state) => state.latestLogEvent);
  const isSystem = useCallback(
    (row: ActivityOpRow) => (systemIds ? isSystemRow(row, systemIds) : false),
    [systemIds]
  );
  return { grouped, raw, live, loadError, latestLogEvent, reload, isSystem };
}
