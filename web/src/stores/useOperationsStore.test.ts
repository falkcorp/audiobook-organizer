// file: web/src/stores/useOperationsStore.test.ts
// guid: a1b2c3d4-e5f6-7890-abcd-ef1234567890

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { IDLE_POLL_MS, LIVE_POLL_MS, useOperationsStore } from './useOperationsStore';
import * as api from '../services/api';

// Mock the api module
vi.mock('../services/api');
vi.mock('@mediacore/shell', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@mediacore/shell')>()),
  useAppStore: {
    getState: () => ({
      addNotification: vi.fn(),
    }),
  },
}));

describe('useOperationsStore', () => {
  beforeEach(() => {
    // Reset store to initial state
    useOperationsStore.setState({
      operations: {},
      activeOperations: [],
      loadError: null,
      polling: false,
    });
  });

  it('loadFromServer reads exclusively from v2 timeline endpoint', async () => {
    const v2Op: api.OperationV2 = {
      id: 'op-1',
      def_id: 'scan-def',
      plugin: 'library_scanner',
      display_name: 'Library Scan',
      status: 'running',
      priority: 10,
      notify_level: 0,
      progress_current: 75,
      progress_total: 100,
      progress_message: 'Almost done',
      current_phase: null,
      current_item: null,
      actor_user_id: null,
      parent_id: null,
      queued_at: '2026-05-06T09:00:00Z',
      started_at: '2026-05-06T09:01:00Z',
      completed_at: null,
      error_message: null,
      resume_count: 0,
      trace_id: null,
      span_id: null,
    };

    vi.mocked(api.getOperationTimeline).mockResolvedValue([v2Op]);

    await useOperationsStore.getState().loadFromServer();

    expect(api.getOperationTimeline).toHaveBeenCalledTimes(1);
    // v1 endpoints are deleted in UOS-14; only v2 timeline is called

    // The window must be a full day. loadFromServer REPLACES the operations map
    // with whatever this returns, so the window IS the history the UI has. It
    // asked for 15 minutes until 2026-09-08, which made the list read as empty
    // after every restart — a restart drops the SSE stream, onError re-invokes
    // this, and nothing has completed in the previous quarter hour.
    expect(api.getOperationTimeline).toHaveBeenCalledWith(24 * 60);

    const ops = useOperationsStore.getState().activeOperations;
    expect(ops).toHaveLength(1);
    expect(ops[0].id).toBe('op-1');
    expect(ops[0].message).toBe('Almost done');
    expect(ops[0].progress).toBe(75);
  });

  it('maps the server-computed can_finish flag to canFinish, false when absent', async () => {
    const base: api.OperationV2 = {
      id: 'op-asking',
      def_id: 'dedup.full-scan',
      plugin: 'dedup',
      display_name: 'Dedup full scan',
      status: 'interrupted_ask',
      priority: 10,
      notify_level: 1,
      progress_current: 20,
      progress_total: 40,
      progress_message: null,
      current_phase: null,
      current_item: null,
      actor_user_id: null,
      parent_id: null,
      queued_at: '2026-10-30T09:00:00Z',
      started_at: '2026-10-30T09:01:00Z',
      completed_at: null,
      error_message: null,
      resume_count: 0,
      trace_id: null,
      span_id: null,
    };
    vi.mocked(api.getOperationTimeline).mockResolvedValue([
      { ...base, can_finish: true },
      { ...base, id: 'op-asking-v2', def_id: 'library.scan' },
    ]);

    await useOperationsStore.getState().loadFromServer();

    const byId = Object.fromEntries(
      useOperationsStore.getState().activeOperations.map((o) => [o.id, o.canFinish])
    );
    expect(byId).toEqual({ 'op-asking': true, 'op-asking-v2': false });
  });

  it('stores parent_id and v2 fields from v2 operations', async () => {
    const parentV2: api.OperationV2 = {
      id: 'parent-op',
      def_id: 'scan-def',
      plugin: 'library_scanner',
      display_name: 'Library Scan',
      status: 'running',
      priority: 10,
      notify_level: 0,
      progress_current: 50,
      progress_total: 100,
      progress_message: 'Parent',
      current_phase: null,
      current_item: null,
      actor_user_id: null,
      parent_id: null,
      queued_at: '2026-05-06T09:00:00Z',
      started_at: '2026-05-06T09:01:00Z',
      completed_at: null,
      error_message: null,
      resume_count: 0,
      trace_id: null,
      span_id: null,
    };

    const childV2: api.OperationV2 = {
      id: 'child-op',
      def_id: 'index-def',
      plugin: 'indexer',
      display_name: 'Index',
      status: 'running',
      priority: 10,
      notify_level: 0,
      progress_current: 30,
      progress_total: 100,
      progress_message: 'Child',
      current_phase: 'phase-1',
      current_item: 'item-1',
      actor_user_id: null,
      parent_id: 'parent-op',
      queued_at: '2026-05-06T09:00:00Z',
      started_at: null,
      completed_at: null,
      error_message: null,
      resume_count: 0,
      trace_id: null,
      span_id: null,
    };

    vi.mocked(api.getOperationTimeline).mockResolvedValue([parentV2, childV2]);

    await useOperationsStore.getState().loadFromServer();

    const ops = useOperationsStore.getState().activeOperations;
    expect(ops).toHaveLength(2);
    const child = ops.find((op) => op.id === 'child-op');
    expect(child).toBeDefined();
    expect(child?.parent_id).toBe('parent-op');
    expect(child?.current_phase).toBe('phase-1');
    expect(child?.current_item).toBe('item-1');
  });

  it('gracefully handles timeline endpoint failure', async () => {
    vi.mocked(api.getOperationTimeline).mockRejectedValue(new Error('Network error'));

    // Should not throw, just log error
    await expect(useOperationsStore.getState().loadFromServer()).resolves.toBeUndefined();

    // Operations remain empty on failure — and the failure is RECORDED, so a
    // consumer can tell this empty list from a confirmed-empty one (WEB-05).
    expect(useOperationsStore.getState().activeOperations).toHaveLength(0);
    expect(useOperationsStore.getState().loadError).toBe('Network error');
  });

  // The fetch now throws on a 500 and on a network error (it returned [] for
  // both until 2026-09-11). A failed REFRESH must not blank the list the UI
  // already has: that list is the last thing the server confirmed, and
  // replacing it with nothing would render a down server as an idle one.
  it('a failed refresh keeps the previous operations and sets loadError', async () => {
    const previous = {
      id: 'op-prev',
      type: 'scan',
      status: 'running',
      progress: 1,
      total: 2,
      message: 'still going',
    };
    useOperationsStore.setState({
      operations: { [previous.id]: previous },
      activeOperations: [previous],
      liveOperations: [previous],
      groupedOperations: [previous],
    });
    vi.mocked(api.getOperationTimeline).mockRejectedValue(new Error('HTTP 503'));

    await useOperationsStore.getState().loadFromServer();

    const state = useOperationsStore.getState();
    expect(state.activeOperations).toEqual([previous]);
    expect(state.liveOperations).toEqual([previous]);
    expect(state.groupedOperations).toEqual([previous]);
    expect(state.operations['op-prev']).toEqual(previous);
    expect(state.loadError).toBe('HTTP 503');
  });

  it('a successful load clears loadError', async () => {
    useOperationsStore.setState({ loadError: 'HTTP 503' });
    vi.mocked(api.getOperationTimeline).mockResolvedValue([]);

    await useOperationsStore.getState().loadFromServer();

    expect(useOperationsStore.getState().loadError).toBeNull();
  });

  it('startPolling inserts optimistic entry immediately', () => {
    vi.mocked(api.getOperationTimeline).mockResolvedValue([]);

    useOperationsStore.getState().startPolling('op-99', 'scan');

    const ops = useOperationsStore.getState().activeOperations;
    expect(ops).toHaveLength(1);
    expect(ops[0].id).toBe('op-99');
    expect(ops[0].status).toBe('queued');
    expect(ops[0].type).toBe('scan');
  });

  describe('live updates (timeline polling: no event stream until F6)', () => {
    const live = (id: string): api.OperationV2 =>
      ({ id, def_id: 'library.scan', plugin: 'books', status: 'running' }) as api.OperationV2;

    beforeEach(() => {
      vi.useFakeTimers();
      useOperationsStore.getState().stopLiveUpdates();
      useOperationsStore.setState({ liveOperations: [] });
      vi.mocked(api.getOperationTimeline).mockReset();
    });

    afterEach(() => {
      useOperationsStore.getState().stopLiveUpdates();
      vi.useRealTimers();
    });

    it('polls at the live cadence while an operation is live', async () => {
      vi.mocked(api.getOperationTimeline).mockResolvedValue([live('r1')]);
      await useOperationsStore.getState().loadFromServer();
      vi.mocked(api.getOperationTimeline).mockClear();

      useOperationsStore.getState().startLiveUpdates();
      await vi.advanceTimersByTimeAsync(LIVE_POLL_MS * 3);

      expect(api.getOperationTimeline).toHaveBeenCalledTimes(3);
    });

    it('polls at the idle cadence while nothing is live', async () => {
      vi.mocked(api.getOperationTimeline).mockResolvedValue([]);
      useOperationsStore.getState().startLiveUpdates();

      await vi.advanceTimersByTimeAsync(IDLE_POLL_MS - 1);
      expect(api.getOperationTimeline).not.toHaveBeenCalled();
      await vi.advanceTimersByTimeAsync(LIVE_POLL_MS);
      expect(api.getOperationTimeline).toHaveBeenCalledTimes(1);
    });

    it('a second start is a no-op and stop ends the polling', async () => {
      vi.mocked(api.getOperationTimeline).mockResolvedValue([live('r1')]);
      await useOperationsStore.getState().loadFromServer();
      vi.mocked(api.getOperationTimeline).mockClear();

      useOperationsStore.getState().startLiveUpdates();
      useOperationsStore.getState().startLiveUpdates();
      await vi.advanceTimersByTimeAsync(LIVE_POLL_MS);
      expect(api.getOperationTimeline).toHaveBeenCalledTimes(1);

      useOperationsStore.getState().stopLiveUpdates();
      await vi.advanceTimersByTimeAsync(LIVE_POLL_MS * 5);
      expect(api.getOperationTimeline).toHaveBeenCalledTimes(1);
    });

    it('keeps polling after a failed load, keeping the list it had', async () => {
      vi.mocked(api.getOperationTimeline).mockResolvedValue([live('r1')]);
      await useOperationsStore.getState().loadFromServer();
      vi.mocked(api.getOperationTimeline).mockReset();
      vi.mocked(api.getOperationTimeline)
        .mockRejectedValueOnce(new Error('down'))
        .mockResolvedValue([live('r1')]);
      vi.spyOn(console, 'error').mockImplementation(() => {});

      useOperationsStore.getState().startLiveUpdates();
      await vi.advanceTimersByTimeAsync(LIVE_POLL_MS);
      expect(useOperationsStore.getState().loadError).toBe('down');
      expect(useOperationsStore.getState().activeOperations.map((o) => o.id)).toEqual(['r1']);
      await vi.advanceTimersByTimeAsync(LIVE_POLL_MS);
      expect(api.getOperationTimeline).toHaveBeenCalledTimes(2);
      expect(useOperationsStore.getState().loadError).toBeNull();
    });
  });
});
