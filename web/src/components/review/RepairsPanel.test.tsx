// file: web/src/components/review/RepairsPanel.test.tsx
// guid: 3a7e0c95-4d21-4b8f-b6e3-8f1c2d9a5e47
//
// The repairs surface, rendered over the real lane hook with a mocked API, so
// the clicks go through the same dispatch the workspace uses.

import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import * as api from '../../services/api';
import { listAdminUsers } from '../../services/coreIdentity';
import type { Book, OperationV2, RepairFixer, RepairOpRef, RepairRow, RepairRowsFilter } from '../../services/api';
import { RepairsPanel, SKIP_KIND_LABEL } from './RepairsPanel';
import { useRepairsLane } from './lanes/useRepairsLane';
import type { SpineViewMode } from './spine/viewMode';
import { repairsApplyResult, repairsRowsPage } from '../../test/repairsFixtures';
import { pagePaths } from '../../lib/pagePaths';

vi.mock('../../services/api');
vi.mock('../../services/coreIdentity', async (original) => ({
  ...(await original<typeof import('../../services/coreIdentity')>()),
  listAdminUsers: vi.fn(),
}));

const FIXER: RepairFixer = {
  id: 'vg-primary',
  title: 'Version group primary',
  description: 'Crown one primary per version group.',
  last_plan: {
    operation_id: 'plan-1',
    status: 'completed',
    queued_at: '2026-09-27T10:00:00Z',
    completed_at: '2026-09-27T10:01:00Z',
    total: 3,
    applicable: 2,
  },
};

function row(id: string, extra: Partial<RepairRow> = {}): RepairRow {
  return {
    row_id: id,
    book_ids: [`book-${id}`],
    title: `Title ${id}`,
    author: 'Author',
    current: { primary: 'false' },
    proposed: { primary: 'true' },
    reason: `reason ${id}`,
    risk: 'low',
    fingerprint: `fp-${id}`,
    ...extra,
  };
}

const APPLICABLE = [row('g1'), row('g2', { risk: 'review' })];
const SKIPPED = [
  row('g3', { skipped: 'skipped_needs_manual', skip_reason: 'Requires manual review' }),
  row('g4', { skipped: 'skipped_fragment', skip_reason: 'chapter file — use "Merge chapter files into their book": 3 books share the folder' }),
];

function skippedByKind(): Record<string, number> {
  const out: Record<string, number> = {};
  for (const r of SKIPPED) out[r.skipped!] = (out[r.skipped!] ?? 0) + 1;
  return out;
}

const toast = vi.fn();

function Harness({ viewMode }: { viewMode?: SpineViewMode }) {
  const repairs = useRepairsLane(toast, true);
  return <RepairsPanel repairs={repairs} viewMode={viewMode} />;
}

function renderPanel(viewMode?: SpineViewMode) {
  return render(
    <MemoryRouter>
      <Harness viewMode={viewMode} />
    </MemoryRouter>
  );
}

/**
 * Opens a compact row (the default view): its members, evidence, class and an
 * owner row's Apply button live in the opened part.
 */
async function expandRow(user: ReturnType<typeof userEvent.setup>, rowId: string) {
  await user.click(await screen.findByTestId(`repairs-row-expand-${rowId}`));
}

let confirmSpy: ReturnType<typeof vi.spyOn>;

beforeEach(() => {
  vi.resetAllMocks();
  window.localStorage.clear();
  confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(true);
  vi.mocked(api.listRepairFixers).mockResolvedValue([FIXER]);
  vi.mocked(api.getRepairPlanRows).mockImplementation(
    async (fixerId: string, planOpId: string, q: { filter: RepairRowsFilter; offset: number; limit: number }) => {
      const all =
        q.filter === 'applicable'
          ? APPLICABLE
          : q.filter === 'skipped'
            ? SKIPPED
            : SKIPPED.filter((r) => `skipped:${r.skipped}` === q.filter);
      return repairsRowsPage({
        plan_op_id: planOpId,
        fixer_id: fixerId,
        planned_at: '2026-09-27T10:01:00Z',
        filter: q.filter,
        offset: q.offset,
        limit: q.limit,
        total: all.length,
        applicable: APPLICABLE.length,
        skipped_by_kind: skippedByKind(),
        rows: all.slice(q.offset, q.offset + q.limit),
      });
    }
  );
  vi.mocked(api.startRepairApply).mockResolvedValue({
    operation_id: 'apply-1',
    def_id: 'repairs.apply',
    fixer_id: 'vg-primary',
    status: 'queued',
  });
  vi.mocked(api.pollOperationV2).mockResolvedValue({
    id: 'apply-1',
    status: 'completed',
    error_message: null,
  } as OperationV2);
  vi.mocked(api.getRepairApplyResult).mockResolvedValue(repairsApplyResult({
    fixer_id: 'vg-primary',
    plan_op_id: 'plan-1',
    dry_run: false,
    requested: 1,
    by_outcome: { applied: 1 },
    applied: 1,
    changed_since_plan: 0,
    partially_applied: 0,
    failed: 0,
    standdown_held: true,
    rows: [{ row_id: 'g2', outcome: 'applied' }],
  }));
});

afterEach(() => {
  confirmSpy.mockRestore();
});

describe('RepairsPanel', () => {
  it('lists the fixer with its last trial summary and shows the plan rows', async () => {
    renderPanel();
    const fixer = await screen.findByTestId('repairs-fixer-vg-primary');
    expect(within(fixer).getByText('Version group primary')).toBeInTheDocument();
    expect(screen.getByTestId('repairs-fixer-plan-vg-primary')).toHaveTextContent(
      /2 applicable of 3/
    );
    const r1 = await screen.findByTestId('repairs-row-g1');
    expect(within(r1).getByRole('link', { name: 'Title g1' })).toHaveAttribute(
      'href',
      `${pagePaths.library}/book-g1`
    );
    expect(within(r1).getByText('reason g1')).toBeInTheDocument();
    expect(within(screen.getByTestId('repairs-row-g2')).getByText('Review')).toBeInTheDocument();
    // The scan note (behind the header's More) says "pauses", never "blocked".
    expect(screen.queryByText(/blocked/i)).not.toBeInTheDocument();
  });

  it('applies exactly the checked row with dry_run off, then shows its outcome', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g2');
    await user.click(screen.getByRole('checkbox', { name: 'Select Title g2' }));
    expect(screen.getByTestId('repairs-selected-count')).toHaveTextContent('1 selected');

    await user.click(screen.getByTestId('repairs-apply-selected'));

    await screen.findByTestId('repairs-apply-result');
    expect(confirmSpy).toHaveBeenCalledTimes(1);
    expect(confirmSpy.mock.calls[0][0]).toMatch(/^Apply 1 repair row/);
    // The confirm names the row being applied, not just how many.
    expect(confirmSpy.mock.calls[0][0]).toContain('"Title g2" (1 book)');
    expect(api.startRepairApply).toHaveBeenCalledTimes(1);
    expect(api.startRepairApply).toHaveBeenCalledWith('vg-primary', 'plan-1', ['g2']);
    expect(screen.getByTestId('repairs-outcome-g2')).toHaveTextContent('Applied');
    // And so does the "Apply finished" banner.
    expect(screen.getByTestId('repairs-apply-result-rows')).toHaveTextContent(
      'Applied: "Title g2" (1 book).'
    );
    expect(screen.queryByTestId('repairs-outcome-g1')).not.toBeInTheDocument();
    expect(screen.getByTestId('repairs-apply-result')).toHaveTextContent(/Re-run trial/);
  });

  it('says the trial is refreshing after an apply, and leaves Apply on for the next row while it runs', async () => {
    vi.mocked(api.getRepairApplyResult).mockResolvedValue(
      repairsApplyResult({
        fixer_id: 'vg-primary',
        plan_op_id: 'plan-1',
        dry_run: false,
        requested: 1,
        by_outcome: { applied: 1 },
        applied: 1,
        changed_since_plan: 0,
        partially_applied: 0,
        failed: 0,
        standdown_held: true,
        replan_op_id: 'plan-2',
        rows: [{ row_id: 'g2', outcome: 'applied' }],
      })
    );
    // The refreshed trial is still running; the apply itself has completed.
    vi.mocked(api.pollOperationV2).mockImplementation((id: string) =>
      id === 'plan-2'
        ? new Promise<OperationV2>(() => {})
        : Promise.resolve({ id, status: 'completed', error_message: null } as OperationV2)
    );
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g2');
    await user.click(screen.getByRole('checkbox', { name: 'Select Title g2' }));
    await user.click(screen.getByTestId('repairs-apply-selected'));

    const banner = await screen.findByTestId('repairs-trial-running');
    expect(banner).toHaveTextContent(/Refreshing the trial after your apply/);
    expect(screen.getByTestId('repairs-fixer-plan-vg-primary')).toHaveTextContent(/Refreshing after apply/);

    // The refresh takes minutes on a big library: the next row is not held back.
    await user.click(screen.getByRole('checkbox', { name: 'Select Title g1' }));
    expect(screen.getByTestId('repairs-apply-selected')).toBeEnabled();
    expect(screen.getByTestId('repairs-apply-all')).toBeEnabled();
    await user.click(screen.getByTestId('repairs-apply-selected'));
    await waitFor(() => expect(api.startRepairApply).toHaveBeenCalledTimes(2));
    expect(api.startRepairApply).toHaveBeenLastCalledWith('vg-primary', 'plan-1', ['g1']);
  });

  it('keeps Apply off while a trial the reviewer started is running', async () => {
    vi.mocked(api.startRepairPlan).mockResolvedValue({
      operation_id: 'plan-manual',
      def_id: 'repairs.plan',
      fixer_id: 'vg-primary',
      status: 'queued',
    });
    vi.mocked(api.pollOperationV2).mockReturnValue(new Promise<OperationV2>(() => {}));
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g2');
    await user.click(screen.getByRole('checkbox', { name: 'Select Title g2' }));
    expect(screen.getByTestId('repairs-apply-selected')).toBeEnabled();

    await user.click(screen.getByTestId('repairs-rerun-trial'));

    expect(await screen.findByTestId('repairs-trial-running')).toHaveTextContent(/Trial running/);
    expect(screen.getByTestId('repairs-apply-selected')).toBeDisabled();
    expect(screen.getByTestId('repairs-apply-all')).toBeDisabled();
  });

  it('keeps the Apply finished banner after the refreshed trial loads, and Dismiss hides it', async () => {
    vi.mocked(api.getRepairApplyResult).mockResolvedValue(
      repairsApplyResult({
        fixer_id: 'vg-primary',
        plan_op_id: 'plan-1',
        dry_run: false,
        requested: 1,
        by_outcome: { applied: 1 },
        applied: 1,
        changed_since_plan: 0,
        partially_applied: 0,
        failed: 0,
        standdown_held: true,
        replan_op_id: 'plan-2',
        rows: [{ row_id: 'g2', outcome: 'applied' }],
      })
    );
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g2');
    await user.click(screen.getByRole('checkbox', { name: 'Select Title g2' }));
    await user.click(screen.getByTestId('repairs-apply-selected'));

    // The refresh finished at once (pollOperationV2 resolves completed) and the
    // lane is on plan-2, yet the banner is still there.
    await waitFor(() => expect(api.getRepairPlanRows).toHaveBeenCalledWith('vg-primary', 'plan-2', expect.anything(), expect.anything()));
    expect(await screen.findByTestId('repairs-apply-result')).toHaveTextContent(/Applied 1/);
    await user.click(screen.getByTestId('repairs-apply-result-dismiss'));
    expect(screen.queryByTestId('repairs-apply-result')).not.toBeInTheDocument();
  });

  it('shows a retry_later row as Retry later and the banner as a warning with a hint', async () => {
    vi.mocked(api.getRepairApplyResult).mockResolvedValue(repairsApplyResult({
      fixer_id: 'vg-primary',
      plan_op_id: 'plan-1',
      dry_run: false,
      requested: 1,
      by_outcome: { retry_later: 1 },
      applied: 0,
      changed_since_plan: 0,
      partially_applied: 0,
      failed: 0,
      retry_later: 1,
      standdown_held: true,
      rows: [{ row_id: 'g2', outcome: 'retry_later', error: 'memdb is not serving reads' }],
    }));
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g2');
    await user.click(screen.getByRole('checkbox', { name: 'Select Title g2' }));
    await user.click(screen.getByTestId('repairs-apply-selected'));

    const banner = await screen.findByTestId('repairs-apply-result');
    expect(screen.getByTestId('repairs-outcome-g2')).toHaveTextContent('Retry later (nothing written)');
    expect(banner.className).toMatch(/Warning/);
    expect(banner.className).not.toMatch(/Success/);
    expect(banner).toHaveTextContent('retry later 1');
    expect(banner).toHaveTextContent(/could not be checked right now; apply them again in a few minutes/);
    // The outcome chip already says "nothing written"; the hint does not repeat it.
    expect(banner).not.toHaveTextContent(/were not written/);
  });

  it('shows canceled rows as Canceled and the banner and rail as a canceled apply', async () => {
    vi.mocked(api.listRepairFixers).mockResolvedValue([
      {
        ...FIXER,
        last_apply: {
          operation_id: 'apply-0',
          status: 'canceled',
          queued_at: '2026-09-27T10:02:00Z',
          completed_at: '2026-09-27T10:03:00Z',
          dry_run: false,
          by_outcome: { applied: 1, canceled_skipped: 1 },
        },
      },
    ]);
    vi.mocked(api.getRepairApplyResult).mockResolvedValue(repairsApplyResult({
      fixer_id: 'vg-primary',
      plan_op_id: 'plan-1',
      dry_run: false,
      requested: 2,
      by_outcome: { applied: 1, canceled_skipped: 1 },
      applied: 1,
      changed_since_plan: 0,
      partially_applied: 0,
      failed: 0,
      standdown_held: true,
      rows: [
        { row_id: 'g1', outcome: 'applied' },
        { row_id: 'g2', outcome: 'canceled_skipped' },
      ],
    }));
    const user = userEvent.setup();
    renderPanel();
    const fixer = await screen.findByTestId('repairs-fixer-vg-primary');
    expect(fixer).toHaveTextContent('canceled before finishing 1');
    await screen.findByTestId('repairs-row-g2');
    await user.click(screen.getByRole('checkbox', { name: 'Select Title g1' }));
    await user.click(screen.getByRole('checkbox', { name: 'Select Title g2' }));
    await user.click(screen.getByTestId('repairs-apply-selected'));

    const banner = await screen.findByTestId('repairs-apply-result');
    const chip = screen.getByTestId('repairs-outcome-g2');
    expect(chip).toHaveTextContent('Canceled: not applied, or stopped partway');
    expect(chip.className).toMatch(/colorWarning/);
    expect(banner.className).toMatch(/Warning/);
    expect(banner.className).not.toMatch(/Success/);
    expect(banner).toHaveTextContent('canceled before finishing 1');
    expect(banner).toHaveTextContent(/The apply was canceled; rows marked "Canceled" were not applied, or were stopped partway/);
  });

  it('sends nothing when the confirm is cancelled', async () => {
    const user = userEvent.setup();
    confirmSpy.mockReturnValue(false);
    renderPanel();
    await screen.findByTestId('repairs-row-g1');
    await user.click(screen.getByRole('checkbox', { name: 'Select Title g1' }));
    await user.click(screen.getByTestId('repairs-apply-selected'));
    await user.click(screen.getByTestId('repairs-apply-all'));
    expect(confirmSpy).toHaveBeenCalledTimes(2);
    expect(confirmSpy.mock.calls[1][0]).toMatch(/^Apply 2 repair row/);
    expect(api.startRepairApply).not.toHaveBeenCalled();
    expect(screen.queryByTestId('repairs-apply-result')).not.toBeInTheDocument();
  });

  it('shows skipped rows with their reason and no checkbox', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g1');
    await user.click(screen.getByTestId('repairs-tab-skipped'));
    const skipped = await screen.findByTestId('repairs-row-g3');
    expect(within(skipped).getByText('Requires manual review')).toBeInTheDocument();
    expect(within(skipped).queryByRole('checkbox')).not.toBeInTheDocument();
    expect(screen.queryByTestId('repairs-apply-selected')).not.toBeInTheDocument();
  });

  it('shows a preview-only fixer with its rows but no checkbox and no Apply control', async () => {
    vi.mocked(api.listRepairFixers).mockResolvedValue([{ ...FIXER, plan_only: true }]);
    renderPanel();
    await screen.findByTestId('repairs-row-g1');
    expect(screen.getByTestId('repairs-plan-only')).toHaveTextContent(/Preview only/);
    expect(screen.queryByRole('checkbox', { name: 'Select Title g1' })).not.toBeInTheDocument();
    expect(screen.queryByTestId('repairs-apply-selected')).not.toBeInTheDocument();
    expect(screen.queryByTestId('repairs-apply-all')).not.toBeInTheDocument();
    expect(api.startRepairApply).not.toHaveBeenCalled();
  });

  it('gives each skip kind a count that opens exactly its rows', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g1');
    await user.click(screen.getByTestId('repairs-tab-skipped'));
    await screen.findByTestId('repairs-row-g4');
    const fragChip = screen.getByTestId('repairs-skip-kind-skipped_fragment');
    expect(fragChip).toHaveTextContent('Chapter file — use "Merge chapter files into their book" (1)');
    expect(screen.getByTestId('repairs-skip-kind-all')).toHaveTextContent('All skipped (2)');

    await user.click(fragChip);
    expect(api.getRepairPlanRows).toHaveBeenLastCalledWith(
      'vg-primary',
      'plan-1',
      expect.objectContaining({ filter: 'skipped:skipped_fragment', offset: 0 }),
      expect.anything()
    );
    await screen.findByTestId('repairs-row-g4');
    expect(screen.queryByTestId('repairs-row-g3')).not.toBeInTheDocument();
    // Still the skipped tab: no checkboxes, the skip reason shown.
    expect(screen.queryByTestId('repairs-apply-selected')).not.toBeInTheDocument();

    await user.click(screen.getByTestId('repairs-skip-kind-all'));
    await screen.findByTestId('repairs-row-g3');
  });

  it('renders a fixer-list failure as an error with retry', async () => {
    vi.mocked(api.listRepairFixers).mockRejectedValue(new Error('server said no'));
    renderPanel();
    const err = await screen.findByTestId('repairs-fixers-error');
    expect(err).toHaveTextContent('server said no');
    expect(screen.queryByTestId('repairs-no-fixers')).not.toBeInTheDocument();
  });

  it('renders an empty fixer list as empty, not as an error', async () => {
    vi.mocked(api.listRepairFixers).mockResolvedValue([]);
    renderPanel();
    expect(await screen.findByTestId('repairs-no-fixers')).toBeInTheDocument();
    expect(screen.queryByTestId('repairs-fixers-error')).not.toBeInTheDocument();
  });

  it('renders a rows failure as an error, distinct from an empty trial', async () => {
    vi.mocked(api.getRepairPlanRows).mockRejectedValue(new Error('rows exploded'));
    renderPanel();
    expect(await screen.findByTestId('repairs-rows-error')).toHaveTextContent('rows exploded');
    expect(screen.queryByTestId('repairs-rows-empty')).not.toBeInTheDocument();
  });

  it('says the caller lacks permission for a 403 on the rows, with no Retry', async () => {
    vi.mocked(api.getRepairPlanRows).mockRejectedValue(
      Object.assign(new Error('permission denied: settings.manage'), { status: 403 })
    );
    renderPanel();
    const alert = await screen.findByTestId('repairs-rows-forbidden');
    expect(alert).toHaveTextContent(/don't have permission/i);
    expect(alert).toHaveTextContent('permission denied: settings.manage');
    expect(within(alert).queryByRole('button')).not.toBeInTheDocument();
    expect(screen.queryByTestId('repairs-rows-error')).not.toBeInTheDocument();
    expect(screen.queryByTestId('repairs-rows-empty')).not.toBeInTheDocument();
  });

  it('shows a no-permission state, and no trial controls or row reads, for a fixer the server marks not permitted', async () => {
    vi.mocked(api.listRepairFixers).mockResolvedValue([
      { ...FIXER, last_plan: undefined, last_apply: undefined, permitted: false },
    ]);
    renderPanel();
    expect(await screen.findByTestId('repairs-fixer-forbidden')).toHaveTextContent(/don't have permission/i);
    expect(screen.queryByTestId('repairs-no-trial')).not.toBeInTheDocument();
    expect(screen.queryByText('Run trial')).not.toBeInTheDocument();
    expect(api.getRepairPlanRows).not.toHaveBeenCalled();
  });

  it('says so when a trial found nothing to repair', async () => {
    vi.mocked(api.getRepairPlanRows).mockImplementation(async (fixerId, planOpId, q) => (repairsRowsPage({
      plan_op_id: planOpId,
      fixer_id: fixerId,
      planned_at: '2026-09-27T10:01:00Z',
      filter: q.filter,
      offset: 0,
      limit: q.limit,
      total: 0,
      applicable: 0,
      skipped_by_kind: {},
      rows: [],
    })));
    renderPanel();
    expect(await screen.findByTestId('repairs-rows-empty')).toHaveTextContent(/nothing to repair/);
    expect(screen.getByTestId('repairs-apply-all')).toBeDisabled();
  });

  it('offers Run plan again, not Retry, for a stored plan the server says must be re-run', async () => {
    const user = userEvent.setup();
    vi.mocked(api.getRepairPlanRows).mockRejectedValue(
      Object.assign(new Error('repairs: this plan was stored in the old format; run the plan again'), {
        status: 409,
        data: { code: 'REPAIR_PLAN_NEEDS_RERUN' },
      })
    );
    vi.mocked(api.startRepairPlan).mockResolvedValue({
      operation_id: 'plan-3',
      def_id: 'repairs.plan',
      fixer_id: 'vg-primary',
      status: 'queued',
    });
    vi.mocked(api.pollOperationV2).mockReturnValue(new Promise(() => {}));
    renderPanel();
    const alert = await screen.findByTestId('repairs-rows-error');
    expect(alert).toHaveTextContent(/run the plan again/);
    expect(within(alert).queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument();
    await user.click(within(alert).getByTestId('repairs-rows-rerun'));
    await waitFor(() => expect(api.startRepairPlan).toHaveBeenCalledWith('vg-primary'));
  });

  it('keeps Retry for any other rows failure, including a 409 without the re-run code', async () => {
    vi.mocked(api.getRepairPlanRows).mockRejectedValue(
      Object.assign(new Error('plan op is not completed'), { status: 409, data: { code: 'CONFLICT' } })
    );
    renderPanel();
    const alert = await screen.findByTestId('repairs-rows-error');
    expect(within(alert).getByRole('button', { name: 'Retry' })).toBeInTheDocument();
    expect(within(alert).queryByTestId('repairs-rows-rerun')).not.toBeInTheDocument();
  });

  it('offers Run trial when the fixer has no trial yet', async () => {
    const user = userEvent.setup();
    vi.mocked(api.listRepairFixers).mockResolvedValue([{ ...FIXER, last_plan: undefined }]);
    vi.mocked(api.startRepairPlan).mockResolvedValue({
      operation_id: 'plan-2',
      def_id: 'repairs.plan',
      fixer_id: 'vg-primary',
      status: 'queued',
    });
    vi.mocked(api.pollOperationV2).mockReturnValue(new Promise(() => {}));
    renderPanel();
    const empty = await screen.findByTestId('repairs-no-trial');
    await user.click(within(empty).getByRole('button', { name: 'Run trial' }));
    expect(await screen.findByTestId('repairs-trial-running')).toBeInTheDocument();
    expect(api.startRepairPlan).toHaveBeenCalledWith('vg-primary');
    expect(screen.getByTestId('repairs-run-trial-vg-primary')).toBeDisabled();
  });
});

// The fragment-consolidation fixer's rows carry a class, their books and the
// evidence; every count on screen must open its rows and books.
describe('RepairsPanel — classified rows', () => {
  const MOVED = row('moved:P', {
    class: 'moved',
    book_ids: ['P', 'F1', 'F2'],
    title: 'Eldest',
    members: [
      { book_id: 'P', title: 'Eldest', role: 'parent', files: 349, missing_files: 2 },
      { book_id: 'F1', title: '98', role: 'fragment', files: 1 },
      { book_id: 'F2', title: '99', role: 'fragment', files: 1 },
    ],
    evidence: ['a ← row 1: import path', 'b ← row 2: import path', 'c', 'd'],
  });
  const NOPARENT = row('no-parent:x', { class: 'no-parent', book_ids: ['A', 'B', 'C'], title: 'Loose' });

  beforeEach(() => {
    vi.mocked(api.getRepairPlanRows).mockImplementation(
      async (
        fixerId: string,
        planOpId: string,
        q: { filter: RepairRowsFilter; offset: number; limit: number; rowClass?: string }
      ) => {
        const all = q.filter === 'applicable' ? [MOVED, NOPARENT] : [];
        const rows = q.rowClass ? all.filter((r) => r.class === q.rowClass) : all;
        return repairsRowsPage({
          plan_op_id: planOpId,
          fixer_id: fixerId,
          planned_at: '2026-09-28T10:01:00Z',
          filter: q.filter,
          class: q.rowClass,
          offset: q.offset,
          limit: q.limit,
          total: rows.length,
          applicable: 2,
          skipped_by_kind: {},
          by_class: { moved: 1, 'no-parent': 1 },
          by_class_in_filter: (q.filter === 'applicable' ? { moved: 1, 'no-parent': 1 } : {}) as Record<string, number>,
          rows,
        });
      }
    );
  });

  it('shows a chip per class with its count, and a chip click lists exactly that class', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-moved:P');
    expect(screen.getByTestId('repairs-class-moved')).toHaveTextContent('Moved (1)');
    expect(screen.getByTestId('repairs-class-no-parent')).toHaveTextContent('No parent (1)');
    expect(screen.getByTestId('repairs-class-all')).toHaveTextContent('All (2)');

    await user.click(screen.getByTestId('repairs-class-moved'));
    expect(api.getRepairPlanRows).toHaveBeenLastCalledWith(
      'vg-primary',
      'plan-1',
      expect.objectContaining({ rowClass: 'moved' }),
      expect.anything()
    );
    await screen.findByTestId('repairs-row-moved:P');
    await vi.waitFor(() => expect(screen.queryByTestId('repairs-row-no-parent:x')).not.toBeInTheDocument());

    await user.click(screen.getByTestId('repairs-class-all'));
    expect(await screen.findByTestId('repairs-row-no-parent:x')).toBeInTheDocument();
  });

  it('lists every book of a row as a link with its role and file counts', async () => {
    const user = userEvent.setup();
    renderPanel();
    const r = await screen.findByTestId('repairs-row-moved:P');
    await expandRow(user, 'moved:P');
    const toggle = within(r).getByTestId('repairs-row-members-moved:P');
    expect(toggle).toHaveTextContent('3 books in this row');
    await user.click(toggle);
    expect(within(r).getByRole('link', { name: '98' })).toHaveAttribute('href', `${pagePaths.library}/F1`);
    expect(within(r).getByRole('link', { name: '99' })).toHaveAttribute('href', `${pagePaths.library}/F2`);
    expect(within(r).getByText(/parent · 349 files · 2 missing/)).toBeInTheDocument();
    expect(within(r).getAllByText(/fragment · 1 file$/)).toHaveLength(2);
    // A row with no member detail still links every book id.
    const np = screen.getByTestId('repairs-row-no-parent:x');
    await expandRow(user, 'no-parent:x');
    await user.click(within(np).getByTestId('repairs-row-members-no-parent:x'));
    expect(within(np).getByRole('link', { name: 'C' })).toHaveAttribute('href', `${pagePaths.library}/C`);
  });

  it('shows the evidence, folding a long list behind a toggle', async () => {
    const user = userEvent.setup();
    renderPanel();
    await expandRow(user, 'moved:P');
    const ev = await screen.findByTestId('repairs-row-evidence-moved:P');
    expect(within(ev).getByText('a ← row 1: import path')).toBeInTheDocument();
    expect(within(ev).queryByText('d')).not.toBeInTheDocument();
    await user.click(within(ev).getByRole('button', { name: 'Show all 4' }));
    expect(within(ev).getByText('d')).toBeInTheDocument();
    expect(within(screen.getByTestId('repairs-row-moved:P')).getByText('Moved')).toBeInTheDocument();
  });
});

describe('RepairsPanel — skip kinds under a selected class', () => {
  const S_MOVED = row('s-moved', { class: 'moved', skipped: 'skipped_needs_manual', skip_reason: 'Manual review' });
  const S_COPY = row('s-copy', { class: 'copy', skipped: 'skipped_needs_manual', skip_reason: 'Manual review' });
  const A_MOVED = row('a-moved', { class: 'moved' });

  beforeEach(() => {
    vi.mocked(api.getRepairPlanRows).mockImplementation(
      async (
        fixerId: string,
        planOpId: string,
        q: { filter: RepairRowsFilter; offset: number; limit: number; rowClass?: string }
      ) => {
        const skipped = [S_MOVED, S_COPY];
        const applicableRows = [A_MOVED];
        const inFilter =
          q.filter === 'applicable'
            ? applicableRows
            : skipped.filter((r) => q.filter === 'skipped' || q.filter === `skipped:${r.skipped}`);
        const rows = q.rowClass ? inFilter.filter((r) => r.class === q.rowClass) : inFilter;
        const byClass: Record<string, number> = {};
        for (const r of inFilter) byClass[r.class!] = (byClass[r.class!] ?? 0) + 1;
        const kindsInClass: Record<string, number> = {};
        for (const r of skipped.filter((r) => r.class === q.rowClass)) {
          kindsInClass[r.skipped!] = (kindsInClass[r.skipped!] ?? 0) + 1;
        }
        return repairsRowsPage({
          plan_op_id: planOpId,
          fixer_id: fixerId,
          planned_at: '2026-09-29T10:01:00Z',
          filter: q.filter,
          class: q.rowClass,
          offset: q.offset,
          limit: q.limit,
          total: rows.length,
          applicable: applicableRows.length,
          skipped_by_kind: { skipped_needs_manual: 2 },
          by_class: { moved: 2, copy: 1 },
          by_class_in_filter: byClass,
          ...(q.rowClass
            ? {
                skipped_by_kind_in_class: kindsInClass,
                applicable_in_class: applicableRows.filter((r) => r.class === q.rowClass).length,
              }
            : {}),
          rows,
        });
      }
    );
  });

  it('labels the Skipped and Applicable tabs with the selected class\'s counts', async () => {
    const user = userEvent.setup();
    renderPanel();
    await user.click(await screen.findByTestId('repairs-tab-skipped'));
    await screen.findByTestId('repairs-row-s-copy');
    expect(screen.getByTestId('repairs-tab-skipped')).toHaveTextContent('Skipped (2)');
    expect(screen.getByTestId('repairs-tab-applicable')).toHaveTextContent('Applicable (1)');

    await user.click(screen.getByTestId('repairs-class-moved'));
    await vi.waitFor(() => expect(screen.queryByTestId('repairs-row-s-copy')).not.toBeInTheDocument());
    // One skipped row listed (s-moved); the chip under the tabs says 1, and
    // so does the tab the user is on.
    expect(screen.getByTestId('repairs-skip-kind-all')).toHaveTextContent('All skipped (1)');
    expect(screen.getByTestId('repairs-tab-skipped')).toHaveTextContent('Skipped (1)');
    expect(screen.getByTestId('repairs-tab-applicable')).toHaveTextContent('Applicable (1)');

    // copy has no applicable row: its Applicable tab says 0, not the plan's 1.
    await user.click(screen.getByTestId('repairs-class-moved'));
    await screen.findByTestId('repairs-row-s-copy');
    await user.click(screen.getByTestId('repairs-class-copy'));
    await vi.waitFor(() => expect(screen.queryByTestId('repairs-row-s-moved')).not.toBeInTheDocument());
    expect(screen.getByTestId('repairs-tab-skipped')).toHaveTextContent('Skipped (1)');
    expect(screen.getByTestId('repairs-tab-applicable')).toHaveTextContent('Applicable (0)');
  });

  it('labels each kind chip, and All skipped, with the selected class\'s count', async () => {
    const user = userEvent.setup();
    renderPanel();
    await user.click(await screen.findByTestId('repairs-tab-skipped'));
    await screen.findByTestId('repairs-row-s-copy');
    expect(screen.getByTestId('repairs-skip-kind-skipped_needs_manual')).toHaveTextContent('(2)');
    expect(screen.getByTestId('repairs-skip-kind-all')).toHaveTextContent('All skipped (2)');

    await user.click(screen.getByTestId('repairs-class-moved'));
    await vi.waitFor(() => expect(screen.queryByTestId('repairs-row-s-copy')).not.toBeInTheDocument());
    const chip = screen.getByTestId('repairs-skip-kind-skipped_needs_manual');
    expect(chip).toHaveTextContent('Needs manual (1)');
    expect(screen.getByTestId('repairs-skip-kind-all')).toHaveTextContent('All skipped (1)');

    // The chip opens exactly the one row it counts.
    await user.click(chip);
    expect(api.getRepairPlanRows).toHaveBeenLastCalledWith(
      'vg-primary',
      'plan-1',
      expect.objectContaining({ filter: 'skipped:skipped_needs_manual', rowClass: 'moved' }),
      expect.anything()
    );
    await screen.findByTestId('repairs-row-s-moved');
    expect(screen.queryByTestId('repairs-row-s-copy')).not.toBeInTheDocument();
  });
});

describe('RepairsPanel — apply all under a selected class', () => {
  const A_MOVED = row('a-moved', { class: 'moved' });
  const A_COPY = row('a-copy', { class: 'copy' });

  beforeEach(() => {
    vi.mocked(api.getRepairPlanRows).mockImplementation(
      async (
        fixerId: string,
        planOpId: string,
        q: { filter: RepairRowsFilter; offset: number; limit: number; rowClass?: string }
      ) => {
        const applicableRows = [A_MOVED, A_COPY];
        const inFilter = q.filter === 'applicable' ? applicableRows : [];
        const rows = q.rowClass ? inFilter.filter((r) => r.class === q.rowClass) : inFilter;
        const byClass: Record<string, number> = {};
        for (const r of inFilter) byClass[r.class!] = (byClass[r.class!] ?? 0) + 1;
        return repairsRowsPage({
          plan_op_id: planOpId,
          fixer_id: fixerId,
          planned_at: '2026-09-29T10:01:00Z',
          filter: q.filter,
          class: q.rowClass,
          offset: q.offset,
          limit: q.limit,
          total: rows.length,
          applicable: applicableRows.length,
          skipped_by_kind: {},
          by_class: { moved: 1, copy: 1 },
          by_class_in_filter: byClass,
          ...(q.rowClass
            ? {
                skipped_by_kind_in_class: {},
                applicable_in_class: applicableRows.filter((r) => r.class === q.rowClass).length,
              }
            : {}),
          rows: rows.slice(q.offset, q.offset + q.limit),
        });
      }
    );
    vi.mocked(api.getRepairApplyResult).mockResolvedValue(repairsApplyResult({
      fixer_id: 'vg-primary',
      plan_op_id: 'plan-1',
      dry_run: false,
      requested: 1,
      by_outcome: { applied: 1 },
      applied: 1,
      changed_since_plan: 0,
      partially_applied: 0,
      failed: 0,
      standdown_held: true,
      rows: [{ row_id: 'a-moved', outcome: 'applied' }],
    }));
  });

  it('applies only the selected class\'s rows, and says so', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-a-copy');
    expect(screen.getByTestId('repairs-apply-all')).toHaveTextContent('Apply all applicable (2)');

    await user.click(screen.getByTestId('repairs-class-moved'));
    await vi.waitFor(() => expect(screen.queryByTestId('repairs-row-a-copy')).not.toBeInTheDocument());
    const button = screen.getByTestId('repairs-apply-all');
    expect(button).toHaveTextContent('Apply all applicable in this class (1)');

    await user.click(button);
    expect(confirmSpy).toHaveBeenCalledTimes(1);
    expect(confirmSpy.mock.calls[0][0]).toMatch(/^Apply 1 repair row/);
    await vi.waitFor(() => expect(api.startRepairApply).toHaveBeenCalledTimes(1));
    expect(api.startRepairApply).toHaveBeenCalledWith('vg-primary', 'plan-1', ['a-moved']);
    expect(api.getRepairPlanRows).toHaveBeenCalledWith(
      'vg-primary',
      'plan-1',
      expect.objectContaining({ filter: 'applicable', rowClass: 'moved', limit: api.REPAIRS_ROWS_MAX_LIMIT })
    );

    // The applied row is subtracted from its own class only.
    await vi.waitFor(() =>
      expect(screen.getByTestId('repairs-apply-all')).toHaveTextContent('Apply all applicable in this class (0)')
    );
    await user.click(screen.getByTestId('repairs-class-moved'));
    await user.click(await screen.findByTestId('repairs-class-copy'));
    await vi.waitFor(() => expect(screen.queryByTestId('repairs-row-a-moved')).not.toBeInTheDocument());
    expect(screen.getByTestId('repairs-apply-all')).toHaveTextContent('Apply all applicable in this class (1)');
  });
});

describe('RepairsPanel — owner rows', () => {
  const OWNER = row('own', {
    title: 'Many Parts',
    skipped: 'skipped_needs_manual',
    skip_reason: 'Manual review required',
    owner_applicable: true,
    owner_apply_reason: 'byte-identical to the parent file (content hash); only database rows change',
    owner_writes: ['book-own'],
    evidence: ['content sha256 abc123 = parent'],
  });
  const PLAIN = row('man', { skipped: 'skipped_needs_manual', skip_reason: 'Manual review' });

  beforeEach(() => {
    vi.mocked(api.getRepairPlanRows).mockImplementation(
      async (fixerId: string, planOpId: string, q: { filter: RepairRowsFilter; offset: number; limit: number }) => {
        const all =
          q.filter === 'applicable'
            ? APPLICABLE
            : q.filter === 'owner_applicable'
              ? [OWNER]
              : [OWNER, PLAIN];
        return repairsRowsPage({
          plan_op_id: planOpId,
          fixer_id: fixerId,
          planned_at: '2026-09-27T10:01:00Z',
          filter: q.filter,
          offset: q.offset,
          limit: q.limit,
          total: all.length,
          applicable: APPLICABLE.length,
          owner_applicable: 1,
          skipped_by_kind: { skipped_needs_manual: 2 },
          rows: all.slice(q.offset, q.offset + q.limit),
        });
      }
    );
    vi.mocked(api.startRepairOwnerApply).mockResolvedValue({
      operation_id: 'apply-own',
      def_id: 'repairs.apply',
      fixer_id: 'vg-primary',
      status: 'queued',
    });
    vi.mocked(api.getRepairApplyResult).mockResolvedValue(repairsApplyResult({
      fixer_id: 'vg-primary',
      plan_op_id: 'plan-1',
      dry_run: false,
      requested: 1,
      by_outcome: { applied: 1 },
      applied: 1,
      changed_since_plan: 0,
      partially_applied: 0,
      failed: 0,
      standdown_held: true,
      owner_rows: 1,
      owner_user_id: 'u-owner',
      rows: [{ row_id: 'own', outcome: 'applied' }],
    }));
  });

  it('shows the proof and an Apply (owner) button on owner rows only, with no checkbox', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g1');
    await user.click(screen.getByTestId('repairs-tab-skipped'));
    const own = await screen.findByTestId('repairs-row-own');
    await expandRow(user, 'own');
    await expandRow(user, 'man');
    expect(within(own).getByText(/byte-identical to the parent file/)).toBeInTheDocument();
    expect(within(own).getByText(/Owner apply: only database rows change; no file is moved or written/)).toBeInTheDocument();
    expect(within(own).getByRole('button', { name: 'Apply (owner)' })).toBeInTheDocument();
    expect(within(own).queryByRole('checkbox')).not.toBeInTheDocument();
    const plain = screen.getByTestId('repairs-row-man');
    expect(within(plain).queryByRole('button', { name: 'Apply (owner)' })).not.toBeInTheDocument();
    // No select-all on this tab.
    expect(screen.queryByText('Select page')).not.toBeInTheDocument();
    expect(screen.queryByTestId('repairs-apply-all')).not.toBeInTheDocument();
  });

  it('says why and disables Apply (owner) when this sign-in is not the Access owner', async () => {
    vi.mocked(api.getRepairOwnerStatus).mockResolvedValue({
      allowed: false,
      reason: 'Owner actions need you to sign in through Cloudflare Access (books.example.com)',
    });
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g1');
    await user.click(screen.getByTestId('repairs-tab-skipped'));
    await expandRow(user, 'own');
    const why = await screen.findByTestId('repairs-owner-why-not-own');
    expect(why).toHaveTextContent('sign in through Cloudflare Access (books.example.com)');
    expect(screen.getByTestId('repairs-owner-apply-own')).toBeDisabled();
    expect(api.startRepairOwnerApply).not.toHaveBeenCalled();
  });

  it('keeps Apply (owner) enabled with no warning for the Access owner', async () => {
    vi.mocked(api.getRepairOwnerStatus).mockResolvedValue({ allowed: true });
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g1');
    await user.click(screen.getByTestId('repairs-tab-skipped'));
    await expandRow(user, 'own');
    expect(await screen.findByTestId('repairs-owner-apply-own')).toBeEnabled();
    expect(screen.queryByTestId('repairs-owner-why-not-own')).not.toBeInTheDocument();
  });

  it('offers an Owner apply chip whose count opens exactly the owner rows', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g1');
    await user.click(screen.getByTestId('repairs-tab-skipped'));
    const chip = await screen.findByTestId('repairs-skip-kind-owner');
    expect(chip).toHaveTextContent('Owner apply (1)');
    await user.click(chip);
    await vi.waitFor(() => expect(screen.queryByTestId('repairs-row-man')).not.toBeInTheDocument());
    expect(screen.getByTestId('repairs-row-own')).toBeInTheDocument();
    expect(api.getRepairPlanRows).toHaveBeenLastCalledWith(
      'vg-primary',
      'plan-1',
      expect.objectContaining({ filter: 'owner_applicable' }),
      expect.anything()
    );
  });

  it('confirms naming the book, then applies that one row through the owner endpoint', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g1');
    await user.click(screen.getByTestId('repairs-tab-skipped'));
    await expandRow(user, 'own');
    await user.click(await screen.findByTestId('repairs-owner-apply-own'));

    expect(confirmSpy).toHaveBeenCalledTimes(1);
    const msg = confirmSpy.mock.calls[0][0] as string;
    expect(msg).toContain('"Many Parts"');
    expect(msg).toContain('byte-identical to the parent file (content hash); only database rows change.');
    expect(msg).toContain('Only database rows change: no file is moved or written');
    await vi.waitFor(() =>
      expect(api.startRepairOwnerApply).toHaveBeenCalledWith('vg-primary', 'plan-1', 'own')
    );
    expect(api.startRepairApply).not.toHaveBeenCalled();
    await vi.waitFor(() => expect(screen.getByTestId('repairs-outcome-own')).toHaveTextContent('Applied'));
    expect(screen.queryByTestId('repairs-owner-apply-own')).not.toBeInTheDocument();
  });

  it('leaves the next row\'s Apply on while the refresh after an owner apply runs', async () => {
    vi.mocked(api.getRepairApplyResult).mockResolvedValue(repairsApplyResult({
      fixer_id: 'vg-primary',
      plan_op_id: 'plan-1',
      dry_run: false,
      requested: 1,
      by_outcome: { applied: 1 },
      applied: 1,
      changed_since_plan: 0,
      partially_applied: 0,
      failed: 0,
      standdown_held: true,
      owner_rows: 1,
      owner_user_id: 'u-owner',
      replan_op_id: 'plan-2',
      rows: [{ row_id: 'own', outcome: 'applied' }],
    }));
    vi.mocked(api.pollOperationV2).mockImplementation((id: string) =>
      id === 'plan-2'
        ? new Promise<OperationV2>(() => {})
        : Promise.resolve({ id, status: 'completed', error_message: null } as OperationV2)
    );
    // A second owner row, so the per-row button has a next row to be enabled on.
    const OWNER_NEXT = row('own-next', { ...OWNER, row_id: 'own-next', book_ids: ['book-own-next'], title: 'Hush', owner_writes: ['book-own-next'] });
    const base = vi.mocked(api.getRepairPlanRows).getMockImplementation()!;
    vi.mocked(api.getRepairPlanRows).mockImplementation(async (...args: Parameters<typeof api.getRepairPlanRows>) => {
      const page = await base(...args);
      return page.rows.some((r) => r.row_id === 'own') ? { ...page, rows: [...page.rows, OWNER_NEXT] } : page;
    });
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g1');
    await user.click(screen.getByTestId('repairs-tab-skipped'));
    await expandRow(user, 'own');
    await expandRow(user, 'own-next');
    await user.click(await screen.findByTestId('repairs-owner-apply-own'));
    expect(await screen.findByTestId('repairs-trial-running')).toHaveTextContent(/Refreshing the trial after your apply/);

    // The next owner row's button (RowParts) is on while the refresh runs.
    expect(await screen.findByTestId('repairs-owner-apply-own-next')).toBeEnabled();

    // Back on the applicable rows the next apply is available straight away.
    await user.click(screen.getByTestId('repairs-tab-applicable'));
    await user.click(await screen.findByRole('checkbox', { name: 'Select Title g1' }));
    expect(screen.getByTestId('repairs-apply-selected')).toBeEnabled();
  });

  it('sends nothing when the owner confirm is cancelled', async () => {
    const user = userEvent.setup();
    confirmSpy.mockReturnValue(false);
    renderPanel();
    await screen.findByTestId('repairs-row-g1');
    await user.click(screen.getByTestId('repairs-tab-skipped'));
    await expandRow(user, 'own');
    await user.click(await screen.findByTestId('repairs-owner-apply-own'));
    expect(confirmSpy).toHaveBeenCalledTimes(1);
    expect(api.startRepairOwnerApply).not.toHaveBeenCalled();
    expect(api.startRepairApply).not.toHaveBeenCalled();
  });

  it('never sends an owner row with Apply all applicable', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g1');
    await user.click(screen.getByTestId('repairs-apply-all'));
    await vi.waitFor(() => expect(api.startRepairApply).toHaveBeenCalledTimes(1));
    expect(vi.mocked(api.startRepairApply).mock.calls[0][2]).toEqual(['g1', 'g2']);
    expect(api.startRepairOwnerApply).not.toHaveBeenCalled();
  });

  it('turns Apply all off while it reads the rows its confirm names: a double click opens one confirm', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g1');
    const base = vi.mocked(api.getRepairPlanRows).getMockImplementation()!;
    let release!: () => void;
    const gate = new Promise<void>((r) => {
      release = r;
    });
    vi.mocked(api.getRepairPlanRows).mockImplementationOnce(
      async (...args: Parameters<typeof api.getRepairPlanRows>) => {
        await gate;
        return base(...args);
      }
    );
    await user.dblClick(screen.getByTestId('repairs-apply-all'));
    await vi.waitFor(() => expect(screen.getByTestId('repairs-apply-all')).toBeDisabled());
    expect(screen.getByTestId('repairs-apply-selected')).toBeDisabled();
    expect(confirmSpy).not.toHaveBeenCalled();
    release();
    await vi.waitFor(() => expect(api.startRepairApply).toHaveBeenCalledTimes(1));
    expect(confirmSpy).toHaveBeenCalledTimes(1);
  });
});

describe('SKIP_KIND_LABEL', () => {
  it('words every skip of the Missing files fixer, none alike', () => {
    const kinds = [
      'no_candidate',
      'book_gone',
      'path_changed',
      'not_missing',
      'file_gone',
      'file_tracked',
      'no_file_row',
      'own_row_at_match',
      'shared_match',
      'index_warming',
      'error',
    ];
    for (const kind of kinds) {
      expect(SKIP_KIND_LABEL[kind], kind).toBeTruthy();
      expect(SKIP_KIND_LABEL[kind]).not.toEqual(kind);
    }
    expect(new Set(kinds.map((k) => SKIP_KIND_LABEL[k])).size).toBe(kinds.length);
  });

  it('words every hold of the combined author credits fixer', () => {
    for (const kind of [
      'skipped_split_refused',
      'skipped_implausible_part',
      'skipped_contributor_role',
      'skipped_part_is_narrator',
      'skipped_doubled_author',
      'skipped_anthology',
      'skipped_names_a_title',
      'skipped_not_combined',
      'skipped_ambiguous_author',
      'skipped_user_locked',
      'skipped_relink_series_first',
      'skipped_owner_manual',
    ]) {
      expect(SKIP_KIND_LABEL[kind], kind).toBeTruthy();
      expect(SKIP_KIND_LABEL[kind]).not.toEqual(kind);
    }
  });

  it('words every hold of the merge-cleanup preview', () => {
    for (const kind of [
      'runtime_incomplete',
      'runtime_ambiguous',
      'suspicious',
      'cannot_tell',
      'merge_looks_correct',
      'no_longer_merged',
      'gone',
      'chain_over_cap',
      'cycle_not_head',
      'repoint_ambiguous',
      'repoint_group_no_primary',
      'dead_end_shared',
      'handled_by_version_group_repair',
      'retired_shell',
      'cross_group',
      'swap_target_not_primary',
      'swap_would_not_crown_keeper',
      'group_needs_handoff',
      'sync_redirect_present',
      'owner_says_distinct',
      'owner_veto_unresolvable',
    ]) {
      expect(SKIP_KIND_LABEL[kind], kind).toBeTruthy();
      expect(SKIP_KIND_LABEL[kind]).not.toEqual(kind);
    }
    expect(SKIP_KIND_LABEL.handled_by_version_group_repair).toContain('"Pick the main version of each book"');
  });

  it('points at the fixers by their lane titles, never by a nickname', () => {
    expect(SKIP_KIND_LABEL.skipped_fragment).toContain('"Merge chapter files into their book"');
    expect(SKIP_KIND_LABEL.skipped_swapped_title_author).toContain('"Fix swapped title and author"');
    expect(SKIP_KIND_LABEL.skipped_relink_series_first).not.toMatch(/relink/i);
    for (const label of Object.values(SKIP_KIND_LABEL)) {
      expect(label).not.toMatch(/consolidation fixer|swapped fixer/i);
    }
  });
});

const RAIL_MIN = 200;
const RAIL_MAX = 640;

describe('RepairsPanel — layout', () => {
  it('resizes the fixer list from the keyboard, clamps it, and remembers the width', async () => {
    const user = userEvent.setup();
    const first = renderPanel();
    await screen.findByTestId('repairs-fixer-vg-primary');
    const sep = screen.getByRole('separator', { name: 'Resize fixer list' });
    expect(sep).toHaveAttribute('aria-valuenow', '320');
    sep.focus();
    await user.keyboard('{ArrowRight}{ArrowRight}');
    expect(sep).toHaveAttribute('aria-valuenow', '368');
    for (let i = 0; i < 40; i++) await user.keyboard('{ArrowLeft}');
    expect(sep).toHaveAttribute('aria-valuenow', String(RAIL_MIN));
    for (let i = 0; i < 40; i++) await user.keyboard('{ArrowRight}');
    expect(sep).toHaveAttribute('aria-valuenow', String(RAIL_MAX));
    first.unmount();

    renderPanel();
    await screen.findByTestId('repairs-fixer-vg-primary');
    expect(screen.getByRole('separator', { name: 'Resize fixer list' })).toHaveAttribute(
      'aria-valuenow',
      String(RAIL_MAX)
    );
  });

  it('collapses the fixer description to one line until More is clicked', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-fixer-header');
    const toggle = screen.getByTestId('repairs-description-toggle');
    expect(toggle).toHaveTextContent('More');
    expect(toggle).toHaveAttribute('aria-expanded', 'false');
    expect(screen.getByTestId('repairs-fixer-description')).toHaveStyle({ whiteSpace: 'nowrap' });
    await user.click(toggle);
    expect(toggle).toHaveTextContent('Less');
    expect(screen.getByTestId('repairs-fixer-description')).not.toHaveStyle({ whiteSpace: 'nowrap' });
    expect(within(screen.getByTestId('repairs-fixer-header')).getByText(/pauses briefly/)).toBeInTheDocument();
  });
});

describe('RepairsPanel — view modes', () => {
  // g1 and g2 share a reason (one fix); g3 has its own. Members give the
  // Details view books to look up.
  const V1 = row('v1', {
    reason: 'same fix',
    current: { series: 'Series S', position: '2' },
    proposed: { series: '' },
    book_ids: ['P', 'F1'],
    members: [
      { book_id: 'P', title: 'Title P', role: 'parent', files: 2 },
      { book_id: 'F1', title: 'Title F1', role: 'fragment', files: 1, missing_files: 1 },
    ],
    evidence: ['e1', 'e2', 'e3', 'e4'],
    holds: [
      { kind: 'skipped_mixed_shelf', why: 'files on two shelves', owner_ok: true },
      { kind: 'skipped_unclear_work', why: '"Knightfall" repeats a title', owner_ok: false },
    ],
  });
  const V2 = row('v2', { reason: 'same fix', current: { series: 'Series S' }, proposed: {}, book_ids: ['Q'] });
  const V3 = row('v3', { reason: 'other fix', book_ids: ['R'] });
  const ROWS = [V3, V1, V2];

  const BOOK_P = {
    id: 'P',
    title: 'Title P',
    author_name: 'Author A',
    narrator: 'Reader One',
    series_name: 'Series S',
    series_position_raw: '2',
    duration: 3723,
    file_path: '/stale/path.m4b',
    missing: false,
  } as unknown as Book;

  beforeEach(() => {
    vi.mocked(api.getRepairPlanRows).mockImplementation(
      async (fixerId: string, planOpId: string, q: { filter: RepairRowsFilter; offset: number; limit: number }) => {
        const all = q.filter === 'applicable' ? ROWS : [];
        return repairsRowsPage({
          plan_op_id: planOpId,
          fixer_id: fixerId,
          planned_at: '2026-09-27T10:01:00Z',
          filter: q.filter,
          offset: q.offset,
          limit: q.limit,
          total: all.length,
          applicable: ROWS.length,
          skipped_by_kind: {},
          rows: all.slice(q.offset, q.offset + q.limit),
        });
      }
    );
    vi.mocked(api.getBooksByIds).mockResolvedValue([BOOK_P]);
    vi.mocked(api.getBookFiles).mockResolvedValue({ files: [], count: 0 });
  });

  it('renders each mode with its own testids', async () => {
    const { unmount } = renderPanel('compact');
    expect(await screen.findByTestId('repairs-compact')).toBeInTheDocument();
    expect(screen.getByTestId('repairs-row-summary-v1')).toHaveTextContent(
      'position: 2 → (none); series: Series S → (none)'
    );
    unmount();

    const d = renderPanel('two-column');
    expect(await screen.findByTestId('repairs-details')).toBeInTheDocument();
    expect(screen.getByTestId('repairs-row-now-v1')).toHaveTextContent('series: Series S');
    expect(screen.getByTestId('repairs-row-after-v1')).toHaveTextContent('series: (none)');
    expect(screen.queryByTestId('repairs-compact')).not.toBeInTheDocument();
    d.unmount();

    renderPanel('candidates');
    expect(await screen.findByTestId('repairs-grouped')).toBeInTheDocument();
    expect(screen.getByText(/Set Rows per page to 500 to group more/)).toBeInTheDocument();
    expect(screen.queryByTestId('repairs-compact')).not.toBeInTheDocument();
  });

  it('details: a row with several holds lists each, hard ones marked', async () => {
    renderPanel('two-column');
    const holds = await screen.findByTestId('repairs-row-holds-v1');
    expect(holds).toHaveTextContent('Holds (2)');
    expect(holds).toHaveTextContent('owner may resolveskipped_mixed_shelf: files on two shelves');
    expect(holds).toHaveTextContent('hardskipped_unclear_work: "Knightfall" repeats a title');
    expect(screen.queryByTestId('repairs-row-holds-v2')).not.toBeInTheDocument();
  });

  it('compact: a header sorts the whole list through the server, then clears', async () => {
    const user = userEvent.setup();
    const { unmount } = renderPanel('compact');
    const lastQuery = () => vi.mocked(api.getRepairPlanRows).mock.lastCall![2];
    await user.click(await screen.findByTestId('repairs-sort-reason'));
    await waitFor(() => expect(lastQuery()).toMatchObject({ offset: 0, sort: { key: 'reason', dir: 'asc' } }));
    await user.click(screen.getByTestId('repairs-sort-reason'));
    await waitFor(() => expect(lastQuery().sort).toEqual({ key: 'reason', dir: 'desc' }));

    // Remembered on the next visit.
    unmount();
    renderPanel('compact');
    await user.click(await screen.findByTestId('repairs-sort-reason'));
    await waitFor(() => expect(lastQuery().sort).toBeUndefined());
  });

  it('compact: a column resizes, is remembered, and resets on double-click', async () => {
    const user = userEvent.setup();
    const { unmount } = renderPanel('compact');
    const columns = () =>
      screen.getByTestId('repairs-columns-header').parentElement!.style.getPropertyValue('--repairs-columns');
    const handle = await screen.findByTestId('repairs-col-resize-change');
    const initial = columns();
    handle.focus();
    await user.keyboard('{ArrowRight}');
    expect(columns()).toContain('124px');
    unmount();
    renderPanel('compact');
    fireEvent.doubleClick(await screen.findByTestId('repairs-col-resize-change'));
    expect(columns()).toBe(initial);
  });

  it('compact: the chevron opens the full reason and the evidence', async () => {
    const user = userEvent.setup();
    renderPanel('compact');
    const r = await screen.findByTestId('repairs-row-v1');
    expect(within(r).queryByTestId('repairs-row-evidence-v1')).not.toBeInTheDocument();
    await user.click(within(r).getByTestId('repairs-row-expand-v1'));
    expect(within(r).getByTestId('repairs-row-evidence-v1')).toHaveTextContent('e1');
    expect(within(r).getByTestId('repairs-row-detail-v1')).toHaveTextContent('same fix');
    expect(r).toHaveAttribute('data-expanded', 'true');
    await user.click(within(r).getByTestId('repairs-row-expand-v1'));
    expect(within(r).queryByTestId('repairs-row-evidence-v1')).not.toBeInTheDocument();
  });

  it('details: one book request for every member on the page, then narrator and series', async () => {
    renderPanel('two-column');
    const member = await screen.findByTestId('repairs-member-v1-P');
    await vi.waitFor(() => expect(member).toHaveTextContent('read by Reader One'));
    expect(member).toHaveTextContent('Author A');
    expect(member).toHaveTextContent('Series S #2');
    expect(member).toHaveTextContent('1:02');
    expect(api.getBooksByIds).toHaveBeenCalledTimes(1);
    const ids = vi.mocked(api.getBooksByIds).mock.calls[0][0];
    expect([...ids].sort()).toEqual(['F1', 'P', 'Q', 'R']);
    expect(vi.mocked(api.getBooksByIds).mock.calls[0][1]).toBeInstanceOf(AbortSignal);
    // A member the response did not include says so rather than showing blank.
    expect(screen.getByTestId('repairs-member-v2-Q')).toHaveTextContent('Book not found in the library.');
    // Details shows every line of evidence, no fold.
    expect(within(screen.getByTestId('repairs-row-evidence-v1')).getByText('e4')).toBeInTheDocument();
  });

  it('details: a failed book request shows an error with Retry, and Retry asks again', async () => {
    vi.mocked(api.getBooksByIds).mockRejectedValueOnce(new Error('books exploded'));
    const user = userEvent.setup();
    renderPanel('two-column');
    const err = await screen.findByTestId('repairs-details-books-error');
    expect(err).toHaveTextContent('books exploded');
    expect(screen.getByTestId('repairs-member-v1-P')).toHaveTextContent('Book details could not be loaded.');
    await user.click(within(err).getByRole('button', { name: 'Retry' }));
    await vi.waitFor(() =>
      expect(screen.getByTestId('repairs-member-v1-P')).toHaveTextContent('read by Reader One')
    );
    expect(screen.queryByTestId('repairs-details-books-error')).not.toBeInTheDocument();
    expect(api.getBooksByIds).toHaveBeenCalledTimes(2);
  });

  it('details: Show files fetches the book\'s file rows and lists their paths', async () => {
    vi.mocked(api.getBookFiles).mockResolvedValue({
      files: [{ id: 'f1', book_id: 'P', file_path: '/library/a/b.mp3' } as api.BookFile],
      count: 1,
    });
    const user = userEvent.setup();
    renderPanel('two-column');
    await user.click(await screen.findByTestId('repairs-member-files-v1-P-show'));
    expect(api.getBookFiles).toHaveBeenCalledTimes(1);
    expect(api.getBookFiles).toHaveBeenCalledWith('P', expect.objectContaining({ signal: expect.any(AbortSignal) }));
    const files = await screen.findByTestId('repairs-member-files-v1-P');
    expect(files).toHaveTextContent('/library/a/b.mp3');
    // Never the book's stale file_path.
    expect(screen.queryByText('/stale/path.m4b')).not.toBeInTheDocument();
  });

  it('grouped: rows with the same reason form one group, biggest first', async () => {
    renderPanel('candidates');
    const g0 = await screen.findByTestId('repairs-group-0');
    expect(within(g0).getByText('same fix')).toBeInTheDocument();
    expect(within(g0).getByTestId('repairs-group-0-count')).toHaveTextContent('2 rows');
    expect(within(g0).getByTestId('repairs-group-0-titles')).toHaveTextContent('Title v1 · Title v2');
    const g1 = screen.getByTestId('repairs-group-1');
    expect(within(g1).getByText('other fix')).toBeInTheDocument();
    expect(within(g1).getByTestId('repairs-group-1-count')).toHaveTextContent('1 row');
    expect(screen.queryByTestId('repairs-group-2')).not.toBeInTheDocument();
  });

  it('grouped: the group checkbox ticks exactly its rows', async () => {
    const user = userEvent.setup();
    renderPanel('candidates');
    await screen.findByTestId('repairs-group-0');
    await user.click(screen.getByRole('checkbox', { name: 'Select group: same fix' }));
    expect(screen.getByTestId('repairs-selected-count')).toHaveTextContent('2 selected');
    await user.click(screen.getByTestId('repairs-group-0-expand'));
    expect(screen.getByRole('checkbox', { name: 'Select Title v1' })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: 'Select Title v2' })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: 'Select group: other fix' })).not.toBeChecked();
    // Untick one row: the group reads as partly ticked.
    await user.click(screen.getByRole('checkbox', { name: 'Select Title v2' }));
    expect(screen.getByRole('checkbox', { name: 'Select group: same fix' })).toHaveAttribute(
      'data-indeterminate',
      'true'
    );
    await user.click(screen.getByRole('checkbox', { name: 'Select group: same fix' }));
    expect(screen.getByTestId('repairs-selected-count')).toHaveTextContent('2 selected');
    // A fully ticked group's checkbox unticks exactly its rows.
    await user.click(screen.getByRole('checkbox', { name: 'Select group: other fix' }));
    await user.click(screen.getByRole('checkbox', { name: 'Select group: same fix' }));
    expect(screen.getByTestId('repairs-selected-count')).toHaveTextContent('1 selected');
    expect(screen.getByRole('checkbox', { name: 'Select Title v1' })).not.toBeChecked();
  });

  it('grouped: Apply group sends exactly the group\'s rows through the apply-selected path', async () => {
    const user = userEvent.setup();
    renderPanel('candidates');
    await screen.findByTestId('repairs-group-0');
    // A row of another group is ticked first; Apply group must not send it.
    await user.click(screen.getByRole('checkbox', { name: 'Select group: other fix' }));
    expect(screen.getByTestId('repairs-selected-count')).toHaveTextContent('1 selected');
    await user.click(screen.getByTestId('repairs-group-0-apply'));
    expect(confirmSpy).toHaveBeenCalledTimes(1);
    expect(confirmSpy.mock.calls[0][0]).toMatch(/^Apply 2 repair row/);
    await vi.waitFor(() => expect(api.startRepairApply).toHaveBeenCalledTimes(1));
    expect(vi.mocked(api.startRepairApply).mock.calls[0][2]).toEqual(['v1', 'v2']);
    // The finished apply clears the selection, as Apply selected does.
    await screen.findByTestId('repairs-apply-result');
    expect(screen.getByTestId('repairs-selected-count')).toHaveTextContent('0 selected');
  });

  it('grouped: another group\'s Apply group stays on while the refresh after an apply runs', async () => {
    vi.mocked(api.getRepairApplyResult).mockResolvedValue(repairsApplyResult({
      fixer_id: 'vg-primary',
      plan_op_id: 'plan-1',
      dry_run: false,
      requested: 2,
      by_outcome: { applied: 2 },
      applied: 2,
      changed_since_plan: 0,
      partially_applied: 0,
      failed: 0,
      standdown_held: true,
      replan_op_id: 'plan-2',
      rows: [
        { row_id: 'v1', outcome: 'applied' },
        { row_id: 'v2', outcome: 'applied' },
      ],
    }));
    vi.mocked(api.pollOperationV2).mockImplementation((id: string) =>
      id === 'plan-2'
        ? new Promise<OperationV2>(() => {})
        : Promise.resolve({ id, status: 'completed', error_message: null } as OperationV2)
    );
    const user = userEvent.setup();
    renderPanel('candidates');
    await screen.findByTestId('repairs-group-0');
    await user.click(screen.getByTestId('repairs-group-0-apply'));
    expect(await screen.findByTestId('repairs-trial-running')).toHaveTextContent(/Refreshing the trial after your apply/);
    expect(screen.getByTestId('repairs-group-1-apply')).toBeEnabled();
  });

  it('grouped: a preview-only fixer has no group checkbox and no Apply group', async () => {
    const control = renderPanel('candidates');
    await screen.findByTestId('repairs-group-0');
    expect(screen.getByTestId('repairs-group-0-select')).toBeInTheDocument();
    expect(screen.getByTestId('repairs-group-0-apply')).toBeInTheDocument();
    control.unmount();

    vi.mocked(api.listRepairFixers).mockResolvedValue([{ ...FIXER, plan_only: true }]);
    renderPanel('candidates');
    await screen.findByTestId('repairs-group-0');
    expect(screen.getByTestId('repairs-group-0-count')).toBeInTheDocument();
    expect(screen.queryByTestId('repairs-group-0-select')).not.toBeInTheDocument();
    expect(screen.queryByTestId('repairs-group-0-apply')).not.toBeInTheDocument();
    expect(screen.queryByRole('checkbox', { name: 'Select group: same fix' })).not.toBeInTheDocument();
  });
});

// A fixer whose rows are clusters of books (the chapter-file fixer): a cluster
// row marks its suggested keep among its books, and a cluster with an iTunes
// book is listed as skipped with the reason "iTunes". The Split Books fixer
// that used to share these rows is retired; its tab now lands here.
describe('RepairsPanel — cluster rows', () => {
  const SPLIT_FIXER: RepairFixer = {
    id: 'fragment-consolidation',
    title: 'Merge chapter files into their book',
    description: 'One book stored as several short books, one per chapter file, in one folder.',
    last_plan: {
      operation_id: 'plan-split',
      status: 'completed',
      queued_at: '2026-10-12T10:00:00Z',
      completed_at: '2026-10-12T10:01:00Z',
      total: 2,
      applicable: 1,
    },
  };
  const CLUSTER = row('split:a', {
    class: 'parent',
    book_ids: ['K', 'F1', 'F2'],
    title: 'Book One',
    members: [
      { book_id: 'K', title: 'Book One 01', role: 'keep', files: 1 },
      { book_id: 'F1', title: 'Book One 02', role: 'fragment', files: 1 },
      { book_id: 'F2', title: 'Book One 03', role: 'fragment', files: 1 },
    ],
  });
  const ITUNES = row('split:b', {
    class: 'parent',
    book_ids: ['T1', 'T2', 'T3'],
    title: 'Book Two',
    skipped: 'skipped_itunes',
    skip_reason: 'iTunes',
  });

  beforeEach(() => {
    vi.mocked(api.listRepairFixers).mockResolvedValue([SPLIT_FIXER]);
    vi.mocked(api.getRepairPlanRows).mockImplementation(
      async (fixerId: string, planOpId: string, q: { filter: RepairRowsFilter; offset: number; limit: number }) => {
        const all = q.filter === 'applicable' ? [CLUSTER] : q.filter.startsWith('skipped') ? [ITUNES] : [];
        return repairsRowsPage({
          plan_op_id: planOpId,
          fixer_id: fixerId,
          planned_at: '2026-10-12T10:01:00Z',
          filter: q.filter,
          offset: q.offset,
          limit: q.limit,
          total: all.length,
          applicable: 1,
          skipped_by_kind: { skipped_itunes: 1 },
          rows: all.slice(q.offset, q.offset + q.limit),
        });
      }
    );
  });

  it('lists the fixer by its title and marks the suggested keep among the cluster books', async () => {
    const user = userEvent.setup();
    renderPanel();
    const fixer = await screen.findByTestId('repairs-fixer-fragment-consolidation');
    expect(within(fixer).getByText('Merge chapter files into their book')).toBeInTheDocument();
    const r = await screen.findByTestId('repairs-row-split:a');
    await expandRow(user, 'split:a');
    const toggle = within(r).getByTestId('repairs-row-members-split:a');
    expect(toggle).toHaveTextContent('3 books in this row');
    await user.click(toggle);
    expect(within(r).getByRole('link', { name: 'Book One 01' })).toHaveAttribute('href', `${pagePaths.library}/K`);
    expect(within(r).getAllByText(/^keep · 1 file$/)).toHaveLength(1);
    expect(within(r).getAllByText(/^fragment · 1 file$/)).toHaveLength(2);
  });

  it('lists a cluster with an iTunes book as skipped with the reason iTunes', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-split:a');
    await user.click(screen.getByTestId('repairs-tab-skipped'));
    const skipped = await screen.findByTestId('repairs-row-split:b');
    expect(within(skipped).getByText('iTunes')).toBeInTheDocument();
    expect(within(skipped).queryByRole('checkbox')).not.toBeInTheDocument();
    expect(screen.queryByTestId('repairs-skip-kind-skipped_itunes')).not.toBeInTheDocument();
    expect(screen.getByTestId('repairs-skip-kind-all')).toHaveTextContent('All skipped (1)');
  });
});

// The missing-files fixer (reconcile.missing-files), which takes over from the
// old Reconcile tab (retired in 03-PR10): a match row names the book, its
// missing path, the matched file, the match type and the confidence; a book
// the scan found no file for is a skipped row with the reason "no candidate
// file", counted under its own skip kind.
describe('RepairsPanel — missing files', () => {
  const MISSING_FIXER: RepairFixer = {
    id: 'reconcile.missing-files',
    title: 'Missing files',
    description: 'Books whose file has gone missing, from the latest reconcile scan.',
    last_plan: {
      operation_id: 'plan-missing',
      status: 'completed',
      queued_at: '2026-10-14T10:00:00Z',
      completed_at: '2026-10-14T10:01:00Z',
      total: 2,
      applicable: 1,
    },
  };
  const MATCH = row('missing:B1', {
    class: 'hash',
    book_ids: ['B1'],
    title: 'Book One',
    current: { path: '/library/old/Book One.m4b (missing)' },
    // The row proposes the path only; the match type is its class, and the
    // match type and confidence are in its reason and evidence.
    proposed: { path: '/library/new/Book One.m4b' },
    reason:
      'The file /library/old/Book One.m4b is missing; the scan matched the untracked file /library/new/Book One.m4b by hash (confidence high).',
    evidence: ['reconcile scan scan-1 (completed 2026-10-14 03:00 UTC)', 'matched by hash, confidence high, score 1.00'],
    members: [{ book_id: 'B1', title: 'Book One', role: 'missing', files: 1, missing_files: 1 }],
  });
  const NO_CANDIDATE = row('missing:B2', {
    class: 'no_candidate',
    book_ids: ['B2'],
    title: 'Book Two',
    current: { path: '/library/old/Book Two.m4b (missing)' },
    proposed: undefined,
    skipped: 'no_candidate',
    skip_reason: 'no candidate file',
  });

  beforeEach(() => {
    vi.mocked(api.listRepairFixers).mockResolvedValue([MISSING_FIXER]);
    vi.mocked(api.getRepairPlanRows).mockImplementation(
      async (fixerId: string, planOpId: string, q: { filter: RepairRowsFilter; offset: number; limit: number }) => {
        const all = q.filter === 'applicable' ? [MATCH] : q.filter.startsWith('skipped') ? [NO_CANDIDATE] : [];
        return repairsRowsPage({
          plan_op_id: planOpId,
          fixer_id: fixerId,
          planned_at: '2026-10-14T10:01:00Z',
          filter: q.filter,
          offset: q.offset,
          limit: q.limit,
          total: all.length,
          applicable: 1,
          skipped_by_kind: { no_candidate: 1 },
          rows: all.slice(q.offset, q.offset + q.limit),
        });
      }
    );
  });

  it('lists the fixer titled Missing files and shows book, file, match type and confidence', async () => {
    const user = userEvent.setup();
    renderPanel();
    const fixer = await screen.findByTestId('repairs-fixer-reconcile.missing-files');
    expect(within(fixer).getByText('Missing files')).toBeInTheDocument();
    const r = await screen.findByTestId('repairs-row-missing:B1');
    expect(within(r).getByText('Book One')).toBeInTheDocument();
    expect(screen.getByTestId('repairs-row-summary-missing:B1')).toHaveTextContent(
      /^path: \/library\/old\/Book One\.m4b \(missing\) → \/library\/new\/Book One\.m4b$/
    );
    expect(within(r).getByText(/by hash \(confidence high\)/)).toBeInTheDocument();
    await user.click(screen.getByTestId('repairs-row-expand-missing:B1'));
    expect(screen.getByTestId('repairs-row-evidence-missing:B1')).toHaveTextContent('matched by hash, confidence high');
  });

  it('lists a book with no candidate file as a skipped row with that reason and a clickable count', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-missing:B1');
    await user.click(screen.getByTestId('repairs-tab-skipped'));
    const skipped = await screen.findByTestId('repairs-row-missing:B2');
    expect(within(skipped).getByText('no candidate file')).toBeInTheDocument();
    expect(within(skipped).queryByRole('checkbox')).not.toBeInTheDocument();
    const chip = screen.getByTestId('repairs-skip-kind-no_candidate');
    expect(chip).toHaveTextContent('No candidate file found (1)');
    await user.click(chip);
    expect(vi.mocked(api.getRepairPlanRows)).toHaveBeenLastCalledWith(
      'reconcile.missing-files',
      'plan-missing',
      expect.objectContaining({ filter: 'skipped:no_candidate' }),
      expect.anything()
    );
  });
});

// A row flag (Row.flags) rides alongside class and skip kind, so its count
// spans both tabs; the chip must open exactly the rows it counts.
describe('RepairsPanel — flagged rows', () => {
  const FLAGGED = row('flagged:1', { title: 'Absorbed', class: 'moved', flags: ['combine_undo_aware'] });
  const FLAGGED_SKIPPED = row('flagged:2', {
    title: 'Absorbed too recent',
    class: 'moved',
    flags: ['combine_undo_aware'],
    skipped: 'too_recent',
    skip_reason: 'recent',
  });
  const PLAIN = row('plain:1', { title: 'Plain', class: 'moved' });

  beforeEach(() => {
    vi.mocked(api.getRepairPlanRows).mockImplementation(
      async (
        fixerId: string,
        planOpId: string,
        q: { filter: RepairRowsFilter; offset: number; limit: number; rowClass?: string }
      ) => {
        const rows =
          q.filter === 'flag:combine_undo_aware'
            ? [FLAGGED, FLAGGED_SKIPPED]
            : q.filter === 'applicable'
              ? [FLAGGED, PLAIN]
              : [];
        return repairsRowsPage({
          plan_op_id: planOpId,
          fixer_id: fixerId,
          planned_at: '2026-09-28T10:01:00Z',
          filter: q.filter,
          class: q.rowClass,
          offset: q.offset,
          limit: q.limit,
          total: rows.length,
          applicable: 2,
          skipped_by_kind: { too_recent: 1 },
          by_flag: { combine_undo_aware: 2 },
          by_class: { moved: 2 },
          by_class_in_filter: { moved: 2 } as Record<string, number>,
          rows,
        });
      }
    );
  });

  // Waits for the class-scoped page itself and lets it render, so a chip that
  // is only transiently absent (or present) while the page loads cannot pass.
  async function settledOnClass(rowClass: string) {
    await waitFor(() =>
      expect(api.getRepairPlanRows).toHaveBeenLastCalledWith(
        'vg-primary',
        'plan-1',
        expect.objectContaining({ rowClass }),
        expect.anything()
      )
    );
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20));
    });
  }

  it('hides the flag chips while a row class is selected and no flag is active', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-flagged:1');
    expect(screen.getByTestId('repairs-flag-combine_undo_aware')).toBeInTheDocument();

    await user.click(screen.getByTestId('repairs-class-moved'));
    await settledOnClass('moved');
    expect(screen.getByTestId('repairs-class-moved')).toBeInTheDocument();
    expect(screen.queryByTestId('repairs-flag-combine_undo_aware')).not.toBeInTheDocument();

    await user.click(screen.getByTestId('repairs-class-all'));
    expect(await screen.findByTestId('repairs-flag-combine_undo_aware')).toBeInTheDocument();
  });

  it('keeps the active flag chip, and only it, when a class is picked after the flag; clicking it clears the flag', async () => {
    const user = userEvent.setup();
    // A second flag, so "only the active one" is something the page can fail.
    const base = vi.mocked(api.getRepairPlanRows).getMockImplementation();
    vi.mocked(api.getRepairPlanRows).mockImplementation(async (...args) => {
      const page = await base!(...args);
      return { ...page, by_flag: { combine_undo_aware: 2, other_flag: 1 } };
    });
    renderPanel();
    await screen.findByTestId('repairs-row-flagged:1');
    expect(screen.getByTestId('repairs-flag-other_flag')).toBeInTheDocument();
    await user.click(screen.getByTestId('repairs-flag-combine_undo_aware'));
    await waitFor(() =>
      expect(api.getRepairPlanRows).toHaveBeenLastCalledWith(
        'vg-primary',
        'plan-1',
        expect.objectContaining({ filter: 'flag:combine_undo_aware' }),
        expect.anything()
      )
    );

    await user.click(screen.getByTestId('repairs-class-moved'));
    await settledOnClass('moved');
    // The flag filter is still applied to the class-scoped page ...
    expect(api.getRepairPlanRows).toHaveBeenLastCalledWith(
      'vg-primary',
      'plan-1',
      expect.objectContaining({ filter: 'flag:combine_undo_aware', rowClass: 'moved' }),
      expect.anything()
    );
    // ... so its chip stays, marked active, without the whole-plan count that
    // is not what this list shows.
    const chip = screen.getByTestId('repairs-flag-combine_undo_aware');
    expect(chip).toHaveTextContent('From a combine that can still be undone');
    expect(chip).not.toHaveTextContent('(2)');
    expect(screen.queryByTestId('repairs-flag-other_flag')).not.toBeInTheDocument();

    await user.click(chip);
    await waitFor(() =>
      expect(api.getRepairPlanRows).toHaveBeenLastCalledWith(
        'vg-primary',
        'plan-1',
        expect.objectContaining({ filter: 'applicable', rowClass: 'moved' }),
        expect.anything()
      )
    );
    await settledOnClass('moved');
    expect(screen.queryByTestId('repairs-flag-combine_undo_aware')).not.toBeInTheDocument();
  });

  it('shows a chip per flag with its whole-plan count, and a click lists exactly the flagged rows of both tabs', async () => {
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-flagged:1');
    const chip = screen.getByTestId('repairs-flag-combine_undo_aware');
    expect(chip).toHaveTextContent('From a combine that can still be undone (2)');

    await user.click(chip);
    expect(api.getRepairPlanRows).toHaveBeenLastCalledWith(
      'vg-primary',
      'plan-1',
      expect.objectContaining({ filter: 'flag:combine_undo_aware' }),
      expect.anything()
    );
    expect(await screen.findByTestId('repairs-row-flagged:2')).toBeInTheDocument();
    expect(screen.getByTestId('repairs-row-flagged:1')).toBeInTheDocument();
    expect(screen.queryByTestId('repairs-row-plain:1')).not.toBeInTheDocument();

    // Clicking the active chip goes back to the applicable rows.
    await user.click(screen.getByTestId('repairs-flag-combine_undo_aware'));
    expect(await screen.findByTestId('repairs-row-plain:1')).toBeInTheDocument();
  });
});


describe('RepairsPanel — groups, summaries and API-only fixers', () => {
  const PLAN: RepairOpRef = {
    operation_id: 'plan-gotham',
    status: 'completed',
    queued_at: '2026-11-05T10:00:00Z',
    completed_at: '2026-11-05T10:01:00Z',
    total: 3,
    applicable: 2,
  };
  const LONG_WARNING = 'Moves every file row of the Batcave books. After linking, purging a version deletes the file from disk.';
  // The server's display order, deliberately not alphabetical by id or title: the
  // lane must draw it as it comes.
  const LIST: RepairFixer[] = [
    {
      id: 'zz-batcave-chapters',
      title: 'Merge Batcave chapter files',
      description: LONG_WARNING,
      summary: 'Folds chapter files into the book they belong to.',
      group: 'duplicates',
      group_title: 'Duplicates & split books',
      rank: 1,
      last_plan: PLAN,
    },
    {
      id: 'aa-arkham-copies',
      title: 'Merge duplicate Arkham copies',
      description: 'Keeps the best Arkham copy.',
      summary: 'Keeps the best of two or more identical copies.',
      group: 'duplicates',
      group_title: 'Duplicates & split books',
      rank: 2,
    },
    {
      id: 'mm-robin-titles',
      title: 'Fix junk Robin titles',
      description: 'Replaces junk titles.',
      summary: 'Replaces titles like "01" with the real title.',
      group: 'titles',
      group_title: 'Titles',
      rank: 1,
    },
    {
      id: 'ff-wayne-versions',
      title: 'Retire trashed Wayne books',
      description: 'Preview of the retire step.',
      summary: 'Moves a trashed duplicate onto its survivor.',
      group: 'versions',
      group_title: 'Versions',
      rank: 1,
      plan_only: true,
    },
    {
      id: 'bb-joker-import',
      title: 'Import read status from the Joker export',
      description: 'Needs the export.',
      summary: 'Marks one user\'s books finished from an export.',
      group: 'imports',
      group_title: 'Imports & one-shot tools',
      rank: 1,
      api_only_reason: 'Needs an export file and the user to import it for, so the trial can only be started through the API.',
    },
  ];

  beforeEach(() => {
    vi.mocked(api.listRepairFixers).mockResolvedValue(LIST);
  });

  it('draws one header per group, in the order the server sent, and never re-sorts the fixers', async () => {
    renderPanel();
    await screen.findByTestId('repairs-fixer-zz-batcave-chapters');
    const rail = screen.getByTestId('repairs-rail');
    const headers = Array.from(rail.querySelectorAll('[data-testid^="repairs-group-"]'));
    expect(headers.map((h) => h.textContent)).toEqual([
      'Duplicates & split books',
      'Titles',
      'Versions',
      'Imports & one-shot tools',
    ]);
    const fixerIds = Array.from(rail.querySelectorAll('[data-testid^="repairs-fixer-"]'))
      .map((e) => e.getAttribute('data-testid')!)
      .filter((t) => LIST.some((f) => `repairs-fixer-${f.id}` === t));
    expect(fixerIds).toEqual(LIST.map((f) => `repairs-fixer-${f.id}`));

    // Each header sits directly above the first fixer of its group.
    const before = (a: Element, b: Element) => !!(a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING);
    expect(before(screen.getByTestId('repairs-group-duplicates'), screen.getByTestId('repairs-fixer-zz-batcave-chapters'))).toBe(true);
    expect(before(screen.getByTestId('repairs-fixer-aa-arkham-copies'), screen.getByTestId('repairs-group-titles'))).toBe(true);
    expect(before(screen.getByTestId('repairs-group-titles'), screen.getByTestId('repairs-fixer-mm-robin-titles'))).toBe(true);
    expect(before(screen.getByTestId('repairs-group-imports'), screen.getByTestId('repairs-fixer-bb-joker-import'))).toBe(true);
  });

  it('draws no headers for a server that sends no groups', async () => {
    vi.mocked(api.listRepairFixers).mockResolvedValue([FIXER]);
    renderPanel();
    await screen.findByTestId('repairs-fixer-vg-primary');
    expect(document.querySelector('[data-testid^="repairs-group-"]')).toBeNull();
    // With no summary the rail falls back to the description.
    expect(screen.getByTestId('repairs-fixer-summary-vg-primary')).toHaveTextContent(
      'Crown one primary per version group.'
    );
  });

  it('shows the one-line summary in the rail and keeps the long description for the header', async () => {
    renderPanel();
    const summary = await screen.findByTestId('repairs-fixer-summary-zz-batcave-chapters');
    expect(summary).toHaveTextContent('Folds chapter files into the book they belong to.');
    expect(within(screen.getByTestId('repairs-fixer-zz-batcave-chapters')).queryByText(LONG_WARNING)).toBeNull();
    // The first fixer is selected and its header carries the whole description.
    expect(await screen.findByTestId('repairs-fixer-description')).toHaveTextContent(LONG_WARNING);
  });

  it('badges a preview-only fixer and an API-only fixer, and no other', async () => {
    renderPanel();
    await screen.findByTestId('repairs-fixer-zz-batcave-chapters');
    expect(screen.getByTestId('repairs-badge-preview-ff-wayne-versions')).toHaveTextContent('Preview only');
    expect(screen.getByTestId('repairs-badge-api-only-bb-joker-import')).toHaveTextContent('API only');
    expect(screen.queryByTestId('repairs-badge-preview-bb-joker-import')).toBeNull();
    expect(screen.queryByTestId('repairs-badge-api-only-ff-wayne-versions')).toBeNull();
    expect(screen.queryByTestId('repairs-badge-api-only-zz-batcave-chapters')).toBeNull();
    expect(screen.queryByTestId('repairs-badge-preview-zz-batcave-chapters')).toBeNull();
  });

  it('starts a normal fixer\'s trial with no params', async () => {
    vi.mocked(api.startRepairPlan).mockResolvedValue({
      operation_id: 'plan-new',
      def_id: 'repairs.plan',
      fixer_id: 'mm-robin-titles',
      status: 'queued',
    });
    const user = userEvent.setup();
    renderPanel();
    await user.click(await screen.findByTestId('repairs-run-trial-mm-robin-titles'));
    await waitFor(() => expect(api.startRepairPlan).toHaveBeenCalledTimes(1));
    expect(api.startRepairPlan).toHaveBeenCalledWith('mm-robin-titles');
  });

  it('collects the export and the user before it starts a fixer with an input form', async () => {
    vi.mocked(api.listRepairFixers).mockResolvedValue([{ ...FIXER, input_form: 'audible_export' }]);
    vi.mocked(api.startRepairPlan).mockResolvedValue({
      operation_id: 'plan-new',
      def_id: 'repairs.plan',
      fixer_id: 'vg-primary',
      status: 'queued',
    });
    const account = (id: string, username: string, status = 'active') => ({
      id, username, status, email: '', roles: [], created_at: '2026-01-01T00:00:00Z',
    });
    vi.mocked(listAdminUsers).mockResolvedValue([
      account('u-bruce', 'bruce'),
      account('u-selina', 'selina'),
      account('u-jason', 'jason', 'disabled'),
      account('u-sys', '_system'),
    ]);
    const user = userEvent.setup();
    renderPanel();
    await user.click(await screen.findByTestId('repairs-run-trial-vg-primary'));
    const dialog = await screen.findByRole('dialog');
    expect(api.startRepairPlan).not.toHaveBeenCalled();
    const start = within(dialog).getByRole('button', { name: 'Start trial' });

    await user.upload(
      within(dialog).getByLabelText('Audible library export'),
      new File(['[{"asin":"B0GOTHAM01","is_finished":true,"summary":"x"}]'], 'library.json', { type: 'application/json' })
    );
    expect(await within(dialog).findByText('library.json: 1 title')).toBeInTheDocument();
    // No user is preselected.
    expect(start).toBeDisabled();
    await user.click(within(dialog).getByLabelText('Import for'));
    expect((await screen.findAllByRole('option')).map((o) => o.textContent)).toEqual(['bruce', 'selina']);
    await user.click(screen.getByRole('option', { name: 'selina' }));
    await user.click(start);

    await waitFor(() => expect(api.startRepairPlan).toHaveBeenCalledTimes(1));
    expect(api.startRepairPlan).toHaveBeenCalledWith('vg-primary', {
      target_user_id: 'u-selina',
      items: [{ asin: 'B0GOTHAM01', is_finished: true }],
    });
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  });

  it('disables Run trial for an API-only fixer, explains why in a tooltip, and starts nothing', async () => {
    const user = userEvent.setup();
    renderPanel();
    const run = await screen.findByTestId('repairs-run-trial-bb-joker-import');
    expect(run).toBeDisabled();
    // A disabled button takes no pointer events; fire the click anyway.
    fireEvent.click(run);
    expect(api.startRepairPlan).not.toHaveBeenCalled();

    await user.hover(within(screen.getByTestId('repairs-rail')).getByTestId('repairs-api-only-hint-bb-joker-import'));
    expect(await screen.findByRole('tooltip')).toHaveTextContent(
      'Needs an export file and the user to import it for, so the trial can only be started through the API.'
    );
    // The other fixers' buttons are live.
    expect(screen.getByTestId('repairs-run-trial-mm-robin-titles')).toBeEnabled();
  });

  it('says why in the empty state and offers no live Run trial for a selected API-only fixer', async () => {
    const user = userEvent.setup();
    renderPanel();
    await user.click(await screen.findByTestId('repairs-fixer-bb-joker-import'));
    const empty = await screen.findByTestId('repairs-no-trial');
    expect(empty).toHaveTextContent('No completed trial for this fixer yet.');
    expect(empty).toHaveTextContent('so the trial can only be started through the API');
    expect(within(empty).getByRole('button', { name: 'Run trial' })).toBeDisabled();
    expect(within(screen.getByTestId('repairs-fixer-header')).getByText('API only')).toBeInTheDocument();
    fireEvent.click(within(empty).getByRole('button', { name: 'Run trial' }));
    expect(api.startRepairPlan).not.toHaveBeenCalled();
  });

  it('keeps the rows of an API-only fixer\'s existing plan readable', async () => {
    vi.mocked(api.listRepairFixers).mockResolvedValue([{ ...LIST[4], last_plan: PLAN }]);
    renderPanel();
    expect(await screen.findByTestId('repairs-row-g1')).toBeInTheDocument();
    expect(screen.queryByTestId('repairs-no-trial')).toBeNull();
  });

  it('still offers Apply for an API-only fixer\'s existing plan, and applies the checked row', async () => {
    vi.mocked(api.listRepairFixers).mockResolvedValue([{ ...LIST[4], last_plan: PLAN }]);
    const user = userEvent.setup();
    renderPanel();
    await screen.findByTestId('repairs-row-g2');
    // API-only blocks starting a trial, not applying the plan it already has.
    expect(screen.getAllByTestId('repairs-badge-api-only-bb-joker-import').length).toBeGreaterThan(0);
    await user.click(screen.getByRole('checkbox', { name: 'Select Title g2' }));
    const apply = screen.getByTestId('repairs-apply-selected');
    expect(apply).toBeEnabled();
    expect(screen.getByTestId('repairs-apply-all')).toBeEnabled();

    await user.click(apply);
    await waitFor(() => expect(api.startRepairApply).toHaveBeenCalledTimes(1));
    expect(api.startRepairApply).toHaveBeenCalledWith('bb-joker-import', 'plan-gotham', ['g2']);
  });
});

describe('RepairsPanel — a link to a retired fixer', () => {
  const LIVE: RepairFixer = { id: 'vg-primary', title: 'Fix Gotham version groups', description: 'Fixes groups.' };

  function SeededHarness({ fixerId }: { fixerId: string }) {
    const repairs = useRepairsLane(toast, true, { fixerId });
    return <RepairsPanel repairs={repairs} />;
  }

  function renderSeeded(fixerId: string) {
    return render(
      <MemoryRouter>
        <SeededHarness fixerId={fixerId} />
      </MemoryRouter>
    );
  }

  beforeEach(() => {
    vi.mocked(api.listRepairFixers).mockResolvedValue([LIVE]);
  });

  it.each(['maintenance.normalize-letter-l-ordinals', 'maintenance.relink-stale-series', 'dedup.split-books'])(
    'shows %s labelled retired, keeps the list usable and does not crash',
    async (id) => {
      renderSeeded(id);
      const note = await screen.findByTestId('repairs-fixer-unlisted');
      expect(note).toHaveTextContent(id);
      expect(note).toHaveTextContent('(retired)');
      expect(note).toHaveTextContent('past runs stay in the history');
      expect(screen.getByTestId('repairs-fixer-vg-primary')).toBeInTheDocument();
    }
  );

  it('labels an id this server never lists as not available, not retired', async () => {
    renderSeeded('no.such-fixer');
    const note = await screen.findByTestId('repairs-fixer-unlisted');
    expect(note).toHaveTextContent('(not available)');
    expect(note).not.toHaveTextContent('(retired)');
  });
});

describe('right-click on a repairs row', () => {
  const rightClick = async (rowId: string) =>
    fireEvent.contextMenu(await screen.findByTestId(`repairs-row-${rowId}`), {
      button: 2,
      clientX: 5,
      clientY: 5,
    });
  const labels = () => screen.getAllByRole('menuitem').map((i) => i.textContent);

  it('compact: opens the book, ticks the row and shows its details', async () => {
    renderPanel('compact');
    await rightClick('g1');
    expect(labels()).toEqual([
      'Open book',
      'Open in new tab',
      'Show details',
      'Select',
      'Copy title',
      'Copy book id',
    ]);
    expect(screen.getByRole('menuitem', { name: 'Open in new tab' })).toHaveAttribute('target', '_blank');
    fireEvent.click(screen.getByRole('menuitem', { name: 'Select' }));
    expect(screen.getByRole('checkbox', { name: 'Select Title g1', hidden: true })).toBeChecked();
    await rightClick('g1');
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Show details' }));
    expect(screen.getByTestId('repairs-row-detail-g1')).toBeInTheDocument();
  });

  it('details view: the same menu without the details toggle', async () => {
    vi.mocked(api.getBooksByIds).mockResolvedValue([]);
    renderPanel('two-column');
    await rightClick('g1');
    expect(labels()).toEqual(['Open book', 'Open in new tab', 'Select', 'Copy title', 'Copy book id']);
  });
});
