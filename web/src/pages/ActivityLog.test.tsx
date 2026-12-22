// file: web/src/pages/ActivityLog.test.tsx
// guid: 3f7a1c58-9b2e-4d16-8c40-7e5a2b9d61c3

/**
 * Regression tests for the Activity Log outage of 2026-08-11.
 *
 * The page could turn one open tab into an unbounded server-side memory leak:
 * it fetched twice on mount, polled on a fixed schedule regardless of whether
 * the previous request had returned, and had no error state — so every failure
 * rendered as "No activity entries found." and the user just kept refreshing.
 *
 * These tests pin the four behaviours that stop that:
 *   - a failed load renders an ERROR, distinguishable from an empty log
 *   - mount fetches the feed exactly ONCE
 *   - a poll tick is DROPPED while a request is still in flight
 *   - a failed background refresh does not destroy the visible page
 */

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, screen, waitFor, act, within, fireEvent } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import ActivityLog from './ActivityLog';
import { COMPACT_DAYS_ERROR } from '../components/activity/compactDays';
import { fetchActivitySources, compactActivityLog } from '../services/activityApi';
import type { ActivityEntry } from '../services/activityApi';
import {
  cancelOperation,
  discardOperation,
  finishOperation,
  getOperationResult,
  retryOperation,
  revertOperation,
} from '../services/api';
import { getUndoPreflight } from '../services/versionApi';
// The real fold, not a stub — see the groupedOperations getter below. The store
// module itself is mocked; this one is not.
import { systemRunIds } from '../utils/systemRuns';
import { groupOperations } from '@mediacore/shell';
import type { ActiveOperation } from '../stores/useOperationsStore';
import { pagePaths } from '../lib/pagePaths';

// The page makes TWO kinds of /activity request: the paged feed, and the
// daily-digest list (tier=digest, no "since"). Route them to separate mocks so
// the feed tests keep asserting on the feed alone and digest tests can
// control digest responses independently.
const { feedMock, digestMock } = vi.hoisted(() => ({
  feedMock: vi.fn<typeof import('../services/activityApi').fetchActivity>(),
  digestMock: vi.fn<typeof import('../services/activityApi').fetchActivity>(),
}));

vi.mock('../services/activityApi', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../services/activityApi')>()),
  fetchActivity: vi.fn((filter, opts) =>
    filter?.tier === 'digest' ? digestMock(filter, opts) : feedMock(filter, opts)
  ),
  fetchActivitySources: vi.fn(),
  compactActivityLog: vi.fn(),
}));

vi.mock('../services/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../services/api')>()),
  getOperationLogs: vi.fn().mockResolvedValue([]),
  getOperationResult: vi.fn(),
  cancelOperation: vi.fn().mockResolvedValue(undefined),
  discardOperation: vi.fn().mockResolvedValue(undefined),
  finishOperation: vi.fn().mockResolvedValue({
    id: 'op-asking',
    status: 'queued',
    mode: 'finish_only',
  }),
  retryOperation: vi
    .fn()
    .mockResolvedValue({ id: 'op-requeued-1234', status: 'queued', mode: 'requeued_new' }),
  clearStaleOperations: vi.fn().mockResolvedValue(undefined),
  revertOperation: vi.fn().mockResolvedValue(undefined),
}));

vi.mock('../services/versionApi', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../services/versionApi')>()),
  getUndoPreflight: vi.fn(),
}));

const mockedCancelOperation = vi.mocked(cancelOperation);
const mockedRevertOperation = vi.mocked(revertOperation);
const mockedGetUndoPreflight = vi.mocked(getUndoPreflight);
const mockedDiscardOperation = vi.mocked(discardOperation);
const mockedRetryOperation = vi.mocked(retryOperation);
const mockedFinishOperation = vi.mocked(finishOperation);

vi.mock('../hooks/usePendingFileOps', () => ({
  usePendingFileOps: () => ({ operations: [], count: 0, loading: false }),
}));

// Module-scope state so every selector call sees the SAME function identities.
// Recreating loadFromServer per call would change the deps of the ops-polling
// effect on every render and spin the component forever.
const loadActiveOpsFromServer = vi.fn().mockResolvedValue(undefined);
const operationsStoreState = {
  // activeOperations is the whole 24-hour window; liveOperations is the subset
  // still running. The page reads both — the heading count and the auto-refresh
  // interval must not treat a day of finished jobs as active work — so a mock
  // that omits liveOperations hands the component `undefined.length`.
  activeOperations: [] as unknown[],
  liveOperations: [] as unknown[],
  loadFromServer: loadActiveOpsFromServer,
  latestLogEvent: null,
  // groupedOperations is what the page RENDERS, and it is derived here with the
  // real fold rather than stubbed. A hand-written stub would let a test set up
  // twelve rows and assert twelve rows while production folds them into one —
  // the fixture would be describing a store that does not exist.
  get groupedOperations(): unknown[] {
    return groupOperations(this.activeOperations as ActiveOperation[]);
  },
  get systemRunIds(): ReadonlySet<string> {
    return systemRunIds(this.activeOperations as ActiveOperation[]);
  },
};
vi.mock('../stores/useOperationsStore', () => ({
  useOperationsStore: (selector: (s: typeof operationsStoreState) => unknown) =>
    selector(operationsStoreState),
}));

// The FEED request only. Digest requests go to digestMock.
const mockedFetchActivity = feedMock;
const mockedFetchDigests = digestMock;
const mockedFetchSources = vi.mocked(fetchActivitySources);
const mockedCompact = vi.mocked(compactActivityLog);

const entry = (overrides: Partial<ActivityEntry> = {}): ActivityEntry => ({
  id: 'entry-1',
  timestamp: '2026-08-11T12:00:00Z',
  tier: 'change',
  type: 'book_added',
  level: 'info',
  source: 'server',
  summary: 'Added The Odyssey',
  ...overrides,
});

const renderPage = () =>
  render(
    <MemoryRouter>
      <ActivityLog />
    </MemoryRouter>
  );

// Only the running section is open on first load; every finished section
// starts rolled up. Tests whose fixtures live in Completed/Failed/... open
// everything first so they can assert on the rows themselves.
const renderPageExpanded = async (user: ReturnType<typeof userEvent.setup>) => {
  const result = renderPage();
  await user.click(await screen.findByRole('button', { name: 'Expand All' }));
  return result;
};

beforeEach(() => {
  vi.clearAllMocks();
  localStorage.clear();
  mockedFetchSources.mockResolvedValue({ sources: [] });
  mockedFetchDigests.mockResolvedValue({ entries: [], total: 0 });
  vi.mocked(getOperationResult).mockResolvedValue({ result_data: null });
});

afterEach(() => {
  vi.useRealTimers();
});

describe('ActivityLog error state', () => {
  it('renders an error — not the empty state — when the feed request fails', async () => {
    mockedFetchActivity.mockRejectedValue(new Error('Failed to fetch activity: 500'));

    renderPage();

    const alert = await screen.findByTestId('activity-error');
    expect(alert).toHaveTextContent('Could not load activity');
    expect(alert).toHaveTextContent('Failed to fetch activity: 500');

    // The whole point: a failure must NOT look like an empty log.
    expect(screen.queryByTestId('activity-empty')).not.toBeInTheDocument();
    expect(screen.queryByText(/No activity entries found/i)).not.toBeInTheDocument();
  });

  it('renders the empty state — not an error — when the log is genuinely empty', async () => {
    mockedFetchActivity.mockResolvedValue({ entries: [], total: 0 });

    renderPage();

    expect(await screen.findByTestId('activity-empty')).toBeInTheDocument();
    expect(screen.queryByTestId('activity-error')).not.toBeInTheDocument();
  });

  it('renders the table when entries come back, with no error', async () => {
    mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1 });

    renderPage();

    expect(await screen.findByText('Added The Odyssey')).toBeInTheDocument();
    expect(screen.queryByTestId('activity-error')).not.toBeInTheDocument();
    expect(screen.queryByTestId('activity-empty')).not.toBeInTheDocument();
  });

  it('says the search was partial when the server cut the scan short', async () => {
    mockedFetchActivity.mockResolvedValue({ entries: [], total: 0, partial: true });

    renderPage();

    // Both: the empty state is still shown, but it is no longer presented as
    // the whole answer.
    expect(await screen.findByTestId('activity-partial')).toBeInTheDocument();
    expect(screen.getByTestId('activity-empty')).toBeInTheDocument();
  });

  it('shows no partial notice for a complete answer', async () => {
    mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1, partial: false });

    renderPage();

    expect(await screen.findByText('Added The Odyssey')).toBeInTheDocument();
    expect(screen.queryByTestId('activity-partial')).not.toBeInTheDocument();
  });

  it('keeps the visible page and warns when a BACKGROUND refresh fails', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    mockedFetchActivity.mockResolvedValueOnce({ entries: [entry()], total: 1 });

    renderPage();
    await waitFor(() => expect(screen.getByText('Added The Odyssey')).toBeInTheDocument());

    // Idle auto-refresh interval is 30s (no active ops).
    mockedFetchActivity.mockRejectedValue(new Error('Failed to fetch activity: 503'));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(31_000);
    });

    // Stale-data warning, and the rows the user was reading are still there.
    expect(await screen.findByTestId('activity-stale-error')).toBeInTheDocument();
    expect(screen.getByText('Added The Odyssey')).toBeInTheDocument();
    expect(screen.queryByTestId('activity-error')).not.toBeInTheDocument();
  });
});

describe('ActivityLog request amplification', () => {
  it('fetches the feed exactly once on mount', async () => {
    mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1 });

    renderPage();
    await waitFor(() => expect(screen.getByText('Added The Odyssey')).toBeInTheDocument());

    // Two mount effects both called loadFeed before this fix, so this was 2.
    expect(mockedFetchActivity).toHaveBeenCalledTimes(1);
  });

  it('drops poll ticks while a request is still in flight', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    // Never resolves: the mount request stays outstanding for the whole test,
    // exactly like the prod query that ran for minutes.
    mockedFetchActivity.mockReturnValue(new Promise<never>(() => {}));

    renderPage();
    await waitFor(() => expect(mockedFetchActivity).toHaveBeenCalledTimes(1));

    // Three idle auto-refresh ticks (30s each) go by with the first request
    // still open. Without the in-flight guard each one stacks another
    // full-scan query on the server.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(95_000);
    });

    expect(mockedFetchActivity).toHaveBeenCalledTimes(1);
  });

  it('bounds the default query with a visible time window', async () => {
    mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1 });

    renderPage();
    await waitFor(() => expect(mockedFetchActivity).toHaveBeenCalledTimes(1));

    // The page must not ask for all history by default...
    const filter = mockedFetchActivity.mock.calls[0][0];
    expect(filter?.since).toBeTruthy();
    // ...and it must send RFC3339, not the raw datetime-local value, which the
    // Go handler rejects with a 400.
    expect(filter?.since).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z$/);

    // The window is visible and adjustable, not a silent cap.
    expect(screen.getAllByText(/Default: last 24h — clear for all history/).length).toBeGreaterThan(
      0
    );
  });

  it('passes an abort signal so a superseded request can be cancelled', async () => {
    mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1 });

    renderPage();
    await waitFor(() => expect(mockedFetchActivity).toHaveBeenCalledTimes(1));

    expect(mockedFetchActivity.mock.calls[0][1]?.signal).toBeInstanceOf(AbortSignal);
  });
});

/**
 * Daily digests are one row per UTC day stamped at 00:00. Inside the default
 * 24h "Since" window only today's survived, so the owner saw one digest out of
 * 97 (2026-09-14). Digests now come from their own query with no "since".
 */
describe('ActivityLog daily digests', () => {
  const digest = (day: string): ActivityEntry =>
    entry({
      id: `digest-${day}`,
      timestamp: `${day}T00:00:00Z`,
      tier: 'digest',
      type: 'daily_digest',
      summary: `Digest for ${day}`,
      details: { date: day, counts: { book_added: 3 } },
    });

  it('always excludes the digest tier from the paged feed query', async () => {
    mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1 });

    renderPage();
    await waitFor(() => expect(mockedFetchActivity).toHaveBeenCalledTimes(1));

    const excluded = (mockedFetchActivity.mock.calls[0][0]?.exclude_tiers ?? '').split(',');
    expect(excluded).toContain('digest');
  });

  it('fetches digests with no "since" window', async () => {
    mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1 });

    renderPage();
    await waitFor(() => expect(mockedFetchDigests).toHaveBeenCalledTimes(1));

    const filter = mockedFetchDigests.mock.calls[0][0];
    expect(filter?.tier).toBe('digest');
    expect(filter?.since).toBeUndefined();
    expect(filter?.limit).toBe(30);
    expect(filter?.offset).toBeUndefined();
    expect(mockedFetchDigests.mock.calls[0][1]?.signal).toBeInstanceOf(AbortSignal);
    // The feed itself is still bounded by the default window.
    expect(mockedFetchActivity.mock.calls[0][0]?.since).toBeTruthy();
  });

  it('renders every digest below the feed, newest first, without counting them in the total', async () => {
    mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1 });
    mockedFetchDigests.mockResolvedValue({
      entries: [digest('2026-09-11'), digest('2026-09-13'), digest('2026-09-12')],
      total: 3,
    });

    renderPage();

    const section = await screen.findByTestId('activity-digests');
    expect(await within(section).findByText('Daily digests (3)')).toBeInTheDocument();
    const summaries = within(section)
      .getAllByText(/^Digest for /)
      .map((el) => el.textContent?.match(/Digest for (\S+)/)?.[1]);
    expect(summaries).toEqual(['2026-09-13', '2026-09-12', '2026-09-11']);
    // The feed total is the raw feed's own count — digests are not added in.
    expect(screen.getAllByText('1 entries').length).toBeGreaterThan(0);
  });

  it('lists a month of digests and loads older days on demand', async () => {
    mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1 });
    mockedFetchDigests
      .mockResolvedValueOnce({ entries: [digest('2026-09-13'), digest('2026-09-12')], total: 3 })
      .mockResolvedValueOnce({ entries: [digest('2026-09-11')], total: 3 });

    renderPage();

    const section = await screen.findByTestId('activity-digests');
    expect(await within(section).findByText('Daily digests (2)')).toBeInTheDocument();
    fireEvent.click(within(section).getByTestId('activity-digests-load-older'));

    expect(await within(section).findByText('Daily digests (3)')).toBeInTheDocument();
    const older = mockedFetchDigests.mock.calls[1][0];
    expect(older?.offset).toBe(2);
    expect(older?.limit).toBe(30);
    expect(within(section).queryByTestId('activity-digests-load-older')).not.toBeInTheDocument();
  });

  it('hides the digest list and stops fetching digests when the digest tier is off', async () => {
    mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1 });
    mockedFetchDigests.mockResolvedValue({ entries: [digest('2026-09-13')], total: 1 });

    renderPage();
    expect(await screen.findByText('Daily digests (1)')).toBeInTheDocument();

    fireEvent.click(screen.getAllByText('✓ digest')[0]);

    await waitFor(() => expect(screen.queryByTestId('activity-digests')).not.toBeInTheDocument());
    expect(screen.queryByText(/^Digest for /)).not.toBeInTheDocument();
    expect(mockedFetchDigests).toHaveBeenCalledTimes(1);
    // The feed still excludes digests with the tier off.
    const lastFeed = mockedFetchActivity.mock.calls.at(-1)?.[0];
    expect((lastFeed?.exclude_tiers ?? '').split(',')).toContain('digest');
  });

  it('says the counts are hidden for a digest whose totals the server withheld', async () => {
    mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1 });
    mockedFetchDigests.mockResolvedValue({
      entries: [
        digest('2026-09-13'),
        entry({
          id: 'digest-2026-09-12',
          timestamp: '2026-09-12T00:00:00Z',
          tier: 'digest',
          type: 'daily_digest',
          summary: 'Digest for 2026-09-12',
          details: { date: '2026-09-12', aggregates_withheld: true, items: [] },
        }),
      ],
      total: 2,
    });

    renderPage();

    const section = await screen.findByTestId('activity-digests');
    // Only the withheld digest carries the label, and it prints no zero counts.
    const labels = await within(section).findAllByTestId('digest-counts-hidden');
    expect(labels).toHaveLength(1);
    expect(labels[0]).toHaveTextContent('counts hidden');
    expect(within(section).getAllByText(/3 book added/)).toHaveLength(1);
    expect(within(section).queryByText(/0 /)).not.toBeInTheDocument();
  });
});

/**
 * Expand All / Collapse All in the Active Operations panel.
 *
 * These buttons used to drive only `collapsedParents`, the parent/child op
 * nesting. That nesting is never populated: `registry.WithParent` is the only
 * thing that sets a parent, and it has no production callers, so every
 * operation the API returns has `parent_id: null`. Verified against prod on
 * 2026-09-08 — 40 operations over a 6-hour window, every one parentless.
 * Both buttons recomputed a set that no rendered row consulted, so clicking
 * either did nothing at all.
 *
 * The ops below are deliberately parentless, exactly like real ones.
 */
describe('Active Operations expand/collapse', () => {
  const op = (id: string, status: string, displayName: string) => ({
    id,
    type: 'scan',
    displayName,
    status,
    progress: 1,
    total: 2,
    message: '',
    parent_id: null,
  });

  beforeEach(() => {
    mockedFetchActivity.mockResolvedValue({ entries: [], total: 0 });
    operationsStoreState.activeOperations = [
      op('op-running', 'running', 'Library Scan'),
      op('op-done', 'completed', 'Author Duplicate Scan'),
    ];
  });

  afterEach(() => {
    operationsStoreState.activeOperations = [];
  });

  it('Collapse All hides the operation rows, and Expand All brings them back', async () => {
    const user = userEvent.setup();
    await renderPageExpanded(user);

    // Both sections render their op once everything is open.
    expect(await screen.findByText('Library Scan')).toBeInTheDocument();
    expect(screen.getByText('Author Duplicate Scan')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: 'Collapse All' }));

    // The section headings stay — only their contents roll up.
    // Each section is its own <Collapse unmountOnExit>, so each one leaves the
    // DOM when its own exit transition ends. Wait for both: waiting on one and
    // asserting the other synchronously raced the second transition.
    await waitFor(() => {
      expect(screen.queryByText('Library Scan')).not.toBeInTheDocument();
      expect(screen.queryByText('Author Duplicate Scan')).not.toBeInTheDocument();
    });
    expect(screen.getByText(/^Running \(1\)$/)).toBeInTheDocument();
    expect(screen.getByText(/^Completed \(1\)$/)).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: 'Expand All' }));

    await waitFor(() => {
      expect(screen.getByText('Library Scan')).toBeInTheDocument();
    });
    expect(screen.getByText('Author Duplicate Scan')).toBeInTheDocument();
  });

  it('a section heading toggles just its own section', async () => {
    const user = userEvent.setup();
    await renderPageExpanded(user);

    expect(await screen.findByText('Library Scan')).toBeInTheDocument();
    expect(screen.getByText('Author Duplicate Scan')).toBeInTheDocument();

    await user.click(screen.getByText(/^Completed \(1\)$/));

    // Only the Completed section rolled up; Active is untouched.
    await waitFor(() => {
      expect(screen.queryByText('Author Duplicate Scan')).not.toBeInTheDocument();
    });
    expect(screen.getByText('Library Scan')).toBeInTheDocument();
  });
});

// The housekeeping nobody started (integrations health, update checks) is a
// system run: it is listed in its own System section and counted nowhere else.
describe('Active Operations System section', () => {
  const T0 = Date.UTC(2026, 8, 8, 12, 0, 0);
  beforeEach(() => {
    mockedFetchActivity.mockResolvedValue({ entries: [], total: 0 });
    operationsStoreState.activeOperations = [
      {
        id: 'health',
        type: 'core.integrations.health',
        displayName: 'Probe integration health',
        status: 'completed',
        progress: 1,
        total: 1,
        message: '',
        parent_id: null,
        notify_level: 1,
        finishedAt: T0,
      },
      {
        id: 'scan',
        type: 'library.scan',
        displayName: 'Library Scan',
        status: 'completed',
        progress: 1,
        total: 1,
        message: '',
        parent_id: null,
        notify_level: 0,
        finishedAt: T0 - 60_000,
      },
    ];
  });
  afterEach(() => {
    operationsStoreState.activeOperations = [];
  });

  it('puts a system run in System and keeps it out of Completed', async () => {
    await renderPageExpanded(userEvent.setup());
    expect(await screen.findByText('System (1)')).toBeInTheDocument();
    expect(screen.getByText('Completed (1)')).toBeInTheDocument();
    expect(screen.getByText('Probe integration health')).toBeInTheDocument();
    expect(screen.getByText('Library Scan')).toBeInTheDocument();
  });
});

// The Completed section spans the whole 24-hour window — 80 rows on production —
// and an unpaged list of that buries every section under it, which on this page
// includes Failed. So each section pages at OPS_SECTION_PAGE_SIZE (7).
describe('Active Operations section pagination', () => {
  // Ten jobs, each of its OWN kind, ten minutes apart, newest first. Neither
  // choice is decoration: same-kind runs are folded into one group row (see
  // operationGrouping — the first pass within an idle gap, and since
  // 2026-09-10 a second pass over any same-kind rows that end up adjacent,
  // whatever the gap), so ten identical ops would render as ONE collapsed row
  // and test grouping rather than pagination. Distinct kinds keep them ten
  // independent rows, and the descending timestamps make the page order
  // deterministic instead of leaning on sort stability.
  const T0 = Date.UTC(2026, 8, 8, 12, 0, 0);
  const op = (id: string, status: string, displayName: string, index = 0) => ({
    id,
    type: `scan-${index}`,
    displayName,
    status,
    progress: 1,
    total: 2,
    message: '',
    parent_id: null,
    finishedAt: T0 - index * 10 * 60 * 1000,
  });

  beforeEach(() => {
    mockedFetchActivity.mockResolvedValue({ entries: [], total: 0 });
    operationsStoreState.activeOperations = Array.from({ length: 10 }, (_, i) =>
      op(`done-${i}`, 'completed', `Finished Job ${i}`, i)
    );
  });

  afterEach(() => {
    operationsStoreState.activeOperations = [];
  });

  it('shows one page of rows, and the heading still reports the TOTAL', async () => {
    await renderPageExpanded(userEvent.setup());

    // Page 1 only.
    expect(await screen.findByText('Finished Job 0')).toBeInTheDocument();
    expect(screen.getByText('Finished Job 6')).toBeInTheDocument();
    expect(screen.queryByText('Finished Job 7')).not.toBeInTheDocument();

    // The heading answers "how many completed today?", so it must NOT shrink to
    // the page size — that would make the pagination itself misleading.
    expect(screen.getByText('Completed (10)')).toBeInTheDocument();
    expect(screen.getByText('1–7 of 10')).toBeInTheDocument();
  });

  it('page 2 shows the remainder', async () => {
    const user = userEvent.setup();
    await renderPageExpanded(user);
    await screen.findByText('Finished Job 0');

    await user.click(screen.getByRole('button', { name: /go to page 2/i }));

    expect(await screen.findByText('Finished Job 7')).toBeInTheDocument();
    expect(screen.getByText('Finished Job 9')).toBeInTheDocument();
    expect(screen.queryByText('Finished Job 0')).not.toBeInTheDocument();
    expect(screen.getByText('8–10 of 10')).toBeInTheDocument();
  });

  it('does not paginate a section that fits on one page', async () => {
    operationsStoreState.activeOperations = Array.from({ length: 5 }, (_, i) =>
      op(`done-${i}`, 'completed', `Finished Job ${i}`, i)
    );
    await renderPageExpanded(userEvent.setup());

    expect(await screen.findByText('Finished Job 4')).toBeInTheDocument();
    expect(screen.queryByText(/of 5$/)).not.toBeInTheDocument();
  });
});

// The reported shape, end to end: a dozen consecutive AI-parse runs, each
// COMPLETED-looking and each saying nothing, filling the Completed section.
describe('Active Operations grouping', () => {
  const T0 = Date.UTC(2026, 8, 8, 12, 0, 0);
  const aiParse = (i: number, status = 'failed') => ({
    id: `ai-${i}`,
    def_id: 'library.ai-parse',
    type: 'ai-parse',
    displayName: 'AI Filename Parsing',
    status,
    progress: 0,
    total: 5,
    message: '0/5 book(s) parsed in 0/1 batches; 1 batch failure(s), 0 save failure(s)',
    parent_id: null,
    finishedAt: T0 + i * 20_000,
  });

  beforeEach(() => {
    mockedFetchActivity.mockResolvedValue({ entries: [], total: 0 });
    operationsStoreState.activeOperations = Array.from({ length: 12 }, (_, i) => aiParse(i));
  });

  afterEach(() => {
    operationsStoreState.activeOperations = [];
  });

  it('folds a run of consecutive same-kind ops into one collapsed row', async () => {
    const user = userEvent.setup();
    renderPage();
    // Open just the Failed section by its heading: Expand All would also open
    // the group row, and this test is about the group staying folded.
    await user.click(await screen.findByText('Failed (12)'));

    // One row, not twelve, and it says what it stands for.
    expect(await screen.findByText('AI Filename Parsing')).toBeInTheDocument();
    expect(screen.getAllByText('AI Filename Parsing')).toHaveLength(1);
    expect(screen.getByText('12 runs')).toBeInTheDocument();
    // TWELVE, from one row. The heading is a census of operations, not of
    // rows — folding twelve failures into one row and then reporting "Failed
    // (1)" would re-hide eleven of them, which is the exact defect the whole
    // change exists to fix.
    expect(screen.getByText('Failed (12)')).toBeInTheDocument();
  });

  it('expanding the group reveals every member without changing the count', async () => {
    const user = userEvent.setup();
    renderPage();
    await screen.findByText('Failed (12)');

    // Opens the Failed section AND the group row inside it.
    await user.click(screen.getByRole('button', { name: 'Expand All' }));

    // Parent + 12 children = 13 ROWS, more than one page, so the section pages
    // at 7 and says so. The heading does not move: a number that changed when
    // you clicked a disclosure triangle would be a count of nothing.
    await waitFor(() => {
      expect(screen.getByText('1–7 of 13')).toBeInTheDocument();
    });
    expect(screen.getByText('Failed (12)')).toBeInTheDocument();
  });

  // Grouping must not silently absorb a run that ended differently. The group
  // key includes status precisely so a failure cannot hide inside a run of
  // successes — or land in a section its parent is not in.
  it('does not fold ops of differing status into one group', async () => {
    operationsStoreState.activeOperations = [
      ...Array.from({ length: 6 }, (_, i) => aiParse(i)),
      ...Array.from({ length: 6 }, (_, i) => ({
        ...aiParse(i + 6, 'completed'),
        id: `ai-ok-${i}`,
      })),
    ];

    await renderPageExpanded(userEvent.setup());

    // One group per status, each in its own section.
    await waitFor(() => expect(screen.getAllByText('6 runs')).toHaveLength(2));
    expect(screen.getByText('Failed (6)')).toBeInTheDocument();
    expect(screen.getByText('Completed (6)')).toBeInTheDocument();
  });

  // A group row's id is derived from its members and names no server record, so
  // every control that would act on it by id must be absent.
  it('offers no per-op controls on the group row', async () => {
    await renderPageExpanded(userEvent.setup());
    const countChip = await screen.findByText('12 runs');

    // Scoped to the row: the page toolbar has its own Refresh, and asserting
    // globally would pass or fail on that one instead.
    const row = countChip.closest('.MuiPaper-root') as HTMLElement;
    expect(row).not.toBeNull();
    expect(within(row).queryByRole('button', { name: 'Refresh' })).not.toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: 'Discard' })).not.toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: 'Copy' })).not.toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: /cancel/i })).not.toBeInTheDocument();
  });
});

// Only running work is open when the page loads. Everything that has already
// ended — Completed, Failed, Canceled, Interrupted — starts rolled up, so the
// section that needs watching is the one on screen.
describe('Active Operations default expansion', () => {
  const op = (id: string, status: string, displayName: string) => ({
    id,
    type: 'scan',
    displayName,
    status,
    progress: 1,
    total: 2,
    message: '',
    parent_id: null,
  });

  beforeEach(() => {
    mockedFetchActivity.mockResolvedValue({ entries: [], total: 0 });
    operationsStoreState.activeOperations = [
      op('op-running', 'running', 'Library Scan'),
      op('op-done', 'completed', 'Author Duplicate Scan'),
      op('op-failed', 'failed', 'Metadata Fetch'),
      op('op-canceled', 'canceled', 'Cover Refresh'),
      op('op-interrupted', 'interrupted_restart', 'Hash Backfill'),
    ];
  });

  afterEach(() => {
    operationsStoreState.activeOperations = [];
  });

  it('opens only the running section on first render', async () => {
    renderPage();

    // The running row is visible; every finished row is behind a collapsed
    // heading that still reports its count.
    expect(await screen.findByText('Library Scan')).toBeInTheDocument();
    expect(screen.getByText(/^Completed \(1\)$/)).toBeInTheDocument();
    expect(screen.getByText(/^Failed \(1\)$/)).toBeInTheDocument();
    expect(screen.getByText(/^Canceled \(1\)$/)).toBeInTheDocument();
    expect(screen.getByText(/^Interrupted \(1\)$/)).toBeInTheDocument();
    expect(screen.queryByText('Author Duplicate Scan')).not.toBeInTheDocument();
    expect(screen.queryByText('Metadata Fetch')).not.toBeInTheDocument();
    expect(screen.queryByText('Cover Refresh')).not.toBeInTheDocument();
    expect(screen.queryByText('Hash Backfill')).not.toBeInTheDocument();
  });
});

// A core run's parent_id is real lineage. Each scan-process batch enqueues the
// next as its child, so the running batch's parent is the batch before it,
// which has finished. That parent sits in Completed; the child must still show
// in Running, not vanish under a parent its section never renders (prod,
// 2026-12-20: "Operations — 2 active" over a panel showing only Pending (1)).
describe('Operations whose parent is in another section', () => {
  const op = (id: string, status: string, displayName: string, parent_id: string | null) => ({
    id,
    def_id: 'library.scan-process',
    type: 'scan-process',
    displayName,
    status,
    progress: 1,
    total: 2,
    message: '',
    parent_id,
  });

  beforeEach(() => {
    mockedFetchActivity.mockResolvedValue({ entries: [], total: 0 });
    operationsStoreState.activeOperations = [
      op('batch-1', 'completed', 'Batch One', null),
      op('batch-2', 'completed', 'Batch Two', 'batch-1'),
      op('batch-3', 'completed', 'Batch Three', 'batch-2'),
      op('batch-4', 'running', 'Batch Four', 'batch-3'),
      op('batch-5', 'queued', 'Batch Five', 'batch-4'),
    ];
    operationsStoreState.liveOperations = operationsStoreState.activeOperations.slice(3);
  });

  afterEach(() => {
    operationsStoreState.activeOperations = [];
    operationsStoreState.liveOperations = [];
  });

  it('shows the running child of a finished parent in Running, open by default', async () => {
    renderPage();

    expect(await screen.findByText('Batch Four')).toBeInTheDocument();
    expect(screen.getByText(/^Running \(1\)$/)).toBeInTheDocument();
    expect(screen.getByText(/^Pending \(1\)$/)).toBeInTheDocument();
    expect(screen.getByText(/^Completed \(3\)$/)).toBeInTheDocument();
  });

  it('names running and pending apart in the heading', async () => {
    renderPage();

    expect(await screen.findByText(/Operations — 1 running, 1 pending/)).toBeInTheDocument();
  });

  it('lists the queued child of a running parent in Pending', async () => {
    const user = userEvent.setup();
    await renderPageExpanded(user);

    expect(await screen.findByText('Batch Five')).toBeInTheDocument();
  });
});

// The per-row Refresh icon is gone from finished rows. A finished op cannot
// change, so refreshing it answered nothing; what the user wants on a failed,
// canceled or interrupted run is to run it again.
describe('Active Operations retry and discard controls', () => {
  const op = (id: string, status: string, displayName: string) => ({
    id,
    type: 'scan',
    displayName,
    status,
    progress: 1,
    total: 2,
    message: '',
    parent_id: null,
  });

  const rowOf = (name: string) => {
    const row = screen.getByText(name).closest('.MuiPaper-root') as HTMLElement;
    expect(row).not.toBeNull();
    return row;
  };

  beforeEach(() => {
    mockedFetchActivity.mockResolvedValue({ entries: [], total: 0 });
    operationsStoreState.activeOperations = [
      op('op-running', 'running', 'Library Scan'),
      op('op-done', 'completed', 'Author Duplicate Scan'),
      op('op-failed', 'failed', 'Metadata Fetch'),
      op('op-interrupted', 'interrupted_ask', 'Hash Backfill'),
      op('op-restart', 'interrupted_restart', 'Tag Backfill'),
    ];
  });

  afterEach(() => {
    operationsStoreState.activeOperations = [];
  });

  it('a completed row has neither Refresh nor Retry', async () => {
    await renderPageExpanded(userEvent.setup());
    await screen.findByText('Author Duplicate Scan');

    const row = rowOf('Author Duplicate Scan');
    expect(within(row).queryByRole('button', { name: 'Refresh' })).not.toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: 'Discard' })).not.toBeInTheDocument();
  });

  // Core keeps no params on a run, so a failed run cannot be re-run as it was:
  // Retry is offered only on a run awaiting a decision (api.retryOperation).
  it('a failed row offers no Retry', async () => {
    await renderPageExpanded(userEvent.setup());
    await screen.findByText('Metadata Fetch');

    const row = rowOf('Metadata Fetch');
    expect(within(row).queryByRole('button', { name: 'Refresh' })).not.toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument();
  });

  it('an interrupted row core resumes at its next start offers Discard but no Retry', async () => {
    await renderPageExpanded(userEvent.setup());
    await screen.findByText('Tag Backfill');

    const row = rowOf('Tag Backfill');
    expect(within(row).queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument();
    expect(within(row).getByRole('button', { name: 'Discard' })).toBeInTheDocument();
  });

  // An interrupted op is resumed IN PLACE: same id, so the toast must not claim
  // a new run, the row must leave Interrupted (no Discard/Retry once it is
  // queued), and an open detail view stays on it with its log reloaded.
  it('retrying an interrupted row resumes it in place and keeps its detail view', async () => {
    const user = userEvent.setup();
    // The server resets the row, so the timeline the page reloads next answers
    // the same id as queued. Done inside the retry call, not in a
    // loadFromServer stub: the page also loads on mount, and a one-shot stub
    // there would flip the row before Retry was ever clicked.
    mockedRetryOperation.mockImplementationOnce(async () => {
      operationsStoreState.activeOperations = operationsStoreState.activeOperations.map((o) =>
        (o as { id: string }).id === 'op-interrupted' ? { ...(o as object), status: 'queued' } : o
      );
      return { id: 'op-interrupted', status: 'queued', mode: 'resumed_in_place' };
    });
    const { getOperationLogs } = await import('../services/api');
    // Open the page with this op's detail view already expanded (?op=), the
    // way a deep link or a prior click leaves it.
    render(
      <MemoryRouter initialEntries={['/activity?op=op-interrupted']}>
        <ActivityLog />
      </MemoryRouter>
    );
    await user.click(await screen.findByRole('button', { name: 'Expand All' }));
    const findRow = () =>
      screen.getAllByText('Hash Backfill')[0].closest('.MuiPaper-root') as HTMLElement;
    await waitFor(() => expect(findRow()).not.toBeNull());
    vi.mocked(getOperationLogs).mockClear();

    await user.click(within(findRow()).getByRole('button', { name: 'Retry' }));

    expect(mockedRetryOperation).toHaveBeenCalledWith('op-interrupted');
    expect(await screen.findByText(/Retrying op-inter\S* in place/)).toBeInTheDocument();
    expect(screen.queryByText(/Requeued as/)).not.toBeInTheDocument();
    await waitFor(() => expect(vi.mocked(getOperationLogs)).toHaveBeenCalledWith('op-interrupted'));
    const row = findRow();
    expect(within(row).queryByRole('button', { name: 'Discard' })).not.toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument();
  });

  it('reports the server error when a retry is refused', async () => {
    const user = userEvent.setup();
    mockedRetryOperation.mockRejectedValueOnce(new Error('operation def has no retry'));
    await renderPageExpanded(user);
    await screen.findByText('Hash Backfill');

    await user.click(within(rowOf('Hash Backfill')).getByRole('button', { name: 'Retry' }));

    expect(await screen.findByText(/operation def has no retry/)).toBeInTheDocument();
  });

  // Discard DELETES the record; it does not cancel. The fixture row is
  // interrupted_ask, a run nothing executes until a decision —
  // exactly the shape that answered 404 to the old cancel-based Discard.
  it('an interrupted row offers Retry and Discard; Discard deletes the record', async () => {
    const user = userEvent.setup();
    await renderPageExpanded(user);
    await screen.findByText('Hash Backfill');

    const row = rowOf('Hash Backfill');
    expect(within(row).getByRole('button', { name: 'Retry' })).toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: 'Refresh' })).not.toBeInTheDocument();
    loadActiveOpsFromServer.mockClear();

    await user.click(within(row).getByRole('button', { name: 'Discard' }));

    expect(mockedDiscardOperation).toHaveBeenCalledWith('op-interrupted');
    expect(mockedCancelOperation).not.toHaveBeenCalled();
    await waitFor(() => expect(loadActiveOpsFromServer).toHaveBeenCalled());
    expect(await screen.findByText('Operation discarded')).toBeInTheDocument();
  });

  // The failure is shown, not swallowed: before, a refused Discard went to
  // console.error only and the button looked dead.
  it('reports the server error when a discard is refused', async () => {
    const user = userEvent.setup();
    mockedDiscardOperation.mockRejectedValueOnce(
      new Error('operation op-interrupted is still active; cancel it before discarding')
    );
    await renderPageExpanded(user);
    await screen.findByText('Hash Backfill');

    await user.click(within(rowOf('Hash Backfill')).getByRole('button', { name: 'Discard' }));

    expect(await screen.findByText(/cancel it before discarding/)).toBeInTheDocument();
  });

  it('a running row keeps its Refresh and Cancel, and gets no Retry', async () => {
    renderPage();
    await screen.findByText('Library Scan');

    const row = rowOf('Library Scan');
    expect(within(row).getByRole('button', { name: 'Refresh' })).toBeInTheDocument();
    expect(within(row).getByRole('button', { name: /cancel/i })).toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: 'Discard' })).not.toBeInTheDocument();
  });
});

// "Finish without resuming" is the third decision on a run waiting for one
// (interrupted_ask), next to Retry and Discard. The server says whether a row can
// take it (canFinish); the page never infers that from the status alone.
describe('Active Operations finish-without-resuming control', () => {
  const op = (
    id: string,
    status: string,
    displayName: string,
    index: number,
    canFinish?: boolean
  ) => ({
    id,
    type: `fixer-${index}`,
    displayName,
    status,
    progress: 20,
    total: 40,
    message: '',
    parent_id: null,
    ...(canFinish === undefined ? {} : { canFinish }),
  });

  const rowOf = (name: string) => {
    const row = screen.getByText(name).closest('.MuiPaper-root') as HTMLElement;
    expect(row).not.toBeNull();
    return row;
  };

  beforeEach(() => {
    mockedFetchActivity.mockResolvedValue({ entries: [], total: 0 });
    operationsStoreState.activeOperations = [
      op('op-asking', 'interrupted_ask', 'Dark Knight Returns Fixer', 0, true),
      op('op-asking-v2', 'interrupted_ask', 'Year One Importer', 1, false),
      op('op-quiesced', 'interrupted_quiesced', 'Long Halloween Backfill', 2, true),
      op('op-failed', 'failed', 'Killing Joke Fetch', 3, true),
    ];
  });

  afterEach(() => {
    operationsStoreState.activeOperations = [];
  });

  it('is offered only on an interrupted_ask row the server marks canFinish', async () => {
    await renderPageExpanded(userEvent.setup());
    await screen.findByText('Dark Knight Returns Fixer');

    const finish = { name: 'Finish without resuming' };
    expect(
      within(rowOf('Dark Knight Returns Fixer')).getByRole('button', finish)
    ).toBeInTheDocument();
    // interrupted_ask but the definition has nothing to finish: Retry and Discard only.
    const v2Row = rowOf('Year One Importer');
    expect(within(v2Row).queryByRole('button', finish)).not.toBeInTheDocument();
    expect(within(v2Row).getByRole('button', { name: 'Retry' })).toBeInTheDocument();
    expect(within(v2Row).getByRole('button', { name: 'Discard' })).toBeInTheDocument();
    // canFinish on a row that is not waiting for a decision is ignored.
    expect(
      within(rowOf('Long Halloween Backfill')).queryByRole('button', finish)
    ).not.toBeInTheDocument();
    expect(
      within(rowOf('Killing Joke Fetch')).queryByRole('button', finish)
    ).not.toBeInTheDocument();
  });

  it('finishes the run by id, reloads the list and says so', async () => {
    const user = userEvent.setup();
    await renderPageExpanded(user);
    await screen.findByText('Dark Knight Returns Fixer');
    loadActiveOpsFromServer.mockClear();

    await user.click(
      within(rowOf('Dark Knight Returns Fixer')).getByRole('button', {
        name: 'Finish without resuming',
      })
    );

    expect(mockedFinishOperation).toHaveBeenCalledWith('op-asking');
    expect(mockedRetryOperation).not.toHaveBeenCalled();
    expect(mockedDiscardOperation).not.toHaveBeenCalled();
    await waitFor(() => expect(loadActiveOpsFromServer).toHaveBeenCalled());
    expect(await screen.findByText(/Finishing op-aski.* without resuming/)).toBeInTheDocument();
  });

  it('shows the server reason when the decision is refused', async () => {
    const user = userEvent.setup();
    mockedFinishOperation.mockRejectedValueOnce(
      new Error('operation op-asking changed while the decision was being made')
    );
    await renderPageExpanded(user);
    await screen.findByText('Dark Knight Returns Fixer');

    await user.click(
      within(rowOf('Dark Knight Returns Fixer')).getByRole('button', {
        name: 'Finish without resuming',
      })
    );

    expect(
      await screen.findByText(/changed while the decision was being made/)
    ).toBeInTheDocument();
  });
});

describe('Compact button', () => {
  it('starts the compaction op, reloads the operations list, and says where to watch it', async () => {
    const user = userEvent.setup();
    mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1 });
    mockedCompact.mockResolvedValue({
      operation_id: 'op-42',
      def_id: 'maintenance.compact-activity-log',
      status: 'queued',
    });
    renderPage();
    await screen.findByText('Added The Odyssey');
    loadActiveOpsFromServer.mockClear();

    await user.click(screen.getAllByRole('button', { name: 'Compact' })[0]);
    await user.click(await screen.findByText('Everything (now)'));

    // The API is called with the chosen day count, and NOT awaited for a
    // result: the response is an op id, and the notice points at the list.
    await waitFor(() => {
      expect(mockedCompact).toHaveBeenCalledWith(0);
    });
    const notice = await screen.findByTestId('compact-notice');
    expect(notice).toHaveTextContent('Compaction started');
    expect(notice).toHaveTextContent('op-42');
    expect(notice).toHaveTextContent('operations list');
    expect(loadActiveOpsFromServer).toHaveBeenCalled();
  });

  it('shows the server refusal when a compaction is already running', async () => {
    const user = userEvent.setup();
    mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1 });
    mockedCompact.mockRejectedValue(
      new Error(
        'Failed to start activity compaction: activity compaction is already running (operation op-7)'
      )
    );
    renderPage();
    await screen.findByText('Added The Odyssey');

    await user.click(screen.getAllByRole('button', { name: 'Compact' })[0]);
    await user.click(await screen.findByText('Everything (now)'));

    const notice = await screen.findByTestId('compact-notice');
    expect(notice).toHaveTextContent('already running (operation op-7)');
  });

  it('compacts with a whole custom day count', async () => {
    const user = userEvent.setup();
    mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1 });
    mockedCompact.mockResolvedValue({
      operation_id: 'op-43',
      def_id: 'maintenance.compact-activity-log',
      status: 'queued',
    });
    renderPage();
    await screen.findByText('Added The Odyssey');

    await user.click(screen.getAllByRole('button', { name: 'Compact' })[0]);
    const input = await screen.findByPlaceholderText('Custom days');
    fireEvent.change(input, { target: { value: '7' } });
    fireEvent.keyDown(input, { key: 'Enter' });

    await waitFor(() => {
      expect(mockedCompact).toHaveBeenCalledWith(7);
    });
    expect(mockedCompact).toHaveBeenCalledTimes(1);
  });

  // Compaction is irreversible. "1.75" used to parseInt to 1 and compact
  // everything older than ONE day. ('abc' reaches the page as '' — jsdom
  // sanitizes number inputs — so it duplicates the empty case.)
  it.each(['1.75', '0.5', '0', '-3', '1e3', 'abc', ''])(
    'refuses custom day count %j with an inline error and no API call',
    async (raw) => {
      const user = userEvent.setup();
      mockedFetchActivity.mockResolvedValue({ entries: [entry()], total: 1 });
      renderPage();
      await screen.findByText('Added The Odyssey');

      await user.click(screen.getAllByRole('button', { name: 'Compact' })[0]);
      const input = await screen.findByPlaceholderText('Custom days');
      fireEvent.change(input, { target: { value: raw } });
      fireEvent.keyDown(input, { key: 'Enter' });

      expect(await screen.findByText(COMPACT_DAYS_ERROR)).toBeInTheDocument();
      expect(mockedCompact).not.toHaveBeenCalled();
    }
  );
});

describe('ActivityLog revert asks the preflight first', () => {
  const preflightBase = {
    total_changes: 0,
    already_reverted: 0,
    content_changed: [],
    book_deleted: [],
    re_organized: [],
    safe: 0,
  };
  const organizeEntry = entry({
    id: 'entry-rev',
    type: 'organize_completed',
    operation_id: 'op-purge-0001',
    summary: 'Organize finished',
  });

  it('does not open the dialog when nothing can be restored, and says why', async () => {
    const user = userEvent.setup();
    mockedFetchActivity.mockResolvedValue({ entries: [organizeEntry], total: 1 });
    mockedGetUndoPreflight.mockResolvedValue({
      ...preflightBase,
      total_changes: 1742,
      not_restorable: 1742,
      not_restorable_types: { author_delete: 1742 },
    });

    renderPage();
    await user.click(await screen.findByRole('button', { name: 'Revert operation' }));

    expect(
      await screen.findByText(/Nothing in this operation can be undone automatically/)
    ).toBeInTheDocument();
    expect(mockedGetUndoPreflight).toHaveBeenCalledWith('op-purge-0001');
    expect(screen.queryByText('Revert Operation?')).not.toBeInTheDocument();
    expect(mockedRevertOperation).not.toHaveBeenCalled();
  });

  it('stops offering Undo for an operation the server refused it for (403)', async () => {
    const user = userEvent.setup();
    mockedFetchActivity.mockResolvedValue({ entries: [organizeEntry], total: 1 });
    mockedGetUndoPreflight.mockRejectedValue(
      Object.assign(new Error('permission denied: users.manage'), {
        response: { status: 403, data: {} },
      })
    );

    renderPage();
    await user.click(await screen.findByRole('button', { name: 'Revert operation' }));

    expect(await screen.findByText(/permission denied: users\.manage/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Revert operation' })).not.toBeInTheDocument();
    expect(mockedRevertOperation).not.toHaveBeenCalled();
  });

  it('keeps offering Undo after a preflight that failed for another reason', async () => {
    const user = userEvent.setup();
    mockedFetchActivity.mockResolvedValue({ entries: [organizeEntry], total: 1 });
    mockedGetUndoPreflight.mockRejectedValue(
      Object.assign(new Error('internal error'), { response: { status: 500, data: {} } })
    );

    renderPage();
    await user.click(await screen.findByRole('button', { name: 'Revert operation' }));

    expect(await screen.findByText(/internal error/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Revert operation' })).toBeInTheDocument();
  });

  it('states the restorable count and names the record-only rows in the dialog', async () => {
    const user = userEvent.setup();
    mockedFetchActivity.mockResolvedValue({ entries: [organizeEntry], total: 1 });
    mockedGetUndoPreflight.mockResolvedValue({
      ...preflightBase,
      total_changes: 3,
      safe: 1,
      not_restorable: 2,
      not_restorable_types: { author_delete: 2 },
    });

    renderPage();
    await user.click(await screen.findByRole('button', { name: 'Revert operation' }));

    const plan = await screen.findByTestId('revert-plan');
    expect(plan).toHaveTextContent('Undo 1 change(s) from this operation?');
    expect(plan).toHaveTextContent('2 change(s) are a record only');
    expect(plan).toHaveTextContent('2 author_delete rows');
    expect(screen.queryByText(/undo all tracked changes/i)).not.toBeInTheDocument();
  });
});

// The nightly trash cleanup stores what it kept and what needs attention on its
// operation. Opening the row shows those counts as links, not only the log line.
describe('Trash cleanup result on an expanded operation', () => {
  const cleanupOp = (defId: string) => ({
    id: 'op-night',
    def_id: defId,
    type: 'trash-cleanup',
    displayName: 'Trash Cleanup',
    status: 'completed',
    progress: 1,
    total: 1,
    message: 'Trash cleanup: purged 3 versions',
    parent_id: null,
    finishedAt: Date.UTC(2026, 9, 27, 6, 0, 0),
  });
  const renderOpen = async (opId: string) => {
    const user = userEvent.setup();
    render(
      <MemoryRouter initialEntries={[`/activity?op=${opId}`]}>
        <ActivityLog />
      </MemoryRouter>
    );
    await user.click(await screen.findByRole('button', { name: 'Expand All' }));
  };

  beforeEach(() => {
    mockedFetchActivity.mockResolvedValue({ entries: [], total: 0 });
  });
  afterEach(() => {
    operationsStoreState.activeOperations = [];
  });

  it('links the kept and needs-attention counts and says a merge stopped the run', async () => {
    operationsStoreState.activeOperations = [cleanupOp('maintenance.trash-cleanup')];
    vi.mocked(getOperationResult).mockResolvedValue({
      result_data: {
        purged: 3,
        kept_files: 1,
        kept_version_ids: ['v-kept'],
        kept_book_ids: ['book-kept'],
        needs_attention: 2,
        needs_attention_version_ids: ['v-a', 'v-b'],
        needs_attention_book_ids: ['book-a', 'book-b'],
        stopped_for_merge: true,
      },
    });
    await renderOpen('op-night');

    const panel = await screen.findByTestId('trash-cleanup-result');
    expect(getOperationResult).toHaveBeenCalledWith('op-night');
    expect(within(panel).getByRole('link', { name: '1 version' })).toHaveAttribute(
      'href',
      `${pagePaths.versions}?op=op-night&set=kept`
    );
    expect(within(panel).getByRole('link', { name: '2 versions' })).toHaveAttribute(
      'href',
      `${pagePaths.versions}?op=op-night&set=needs_attention`
    );
    expect(panel).toHaveTextContent('Stopped early: a merge or combine was running');
  });

  it('shows nothing for another kind of operation and does not read its result', async () => {
    operationsStoreState.activeOperations = [cleanupOp('maintenance.compact-activity-log')];
    await renderOpen('op-night');
    await screen.findByText('Trash Cleanup');
    expect(getOperationResult).not.toHaveBeenCalled();
    expect(screen.queryByTestId('trash-cleanup-result')).not.toBeInTheDocument();
  });
});
