// file: web/src/modules/books/pages/FixLibraryCard.test.tsx
// guid: 8c2f4d1e-5b7a-4e93-a0c6-2d9e7b1f3a58

import { render, screen, waitFor, fireEvent, within } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach } from 'vitest';
import { FixLibraryCard, defaultFixMembers } from './FixLibraryCard';
import * as api from '../../../services/api';
import * as coreTasks from '../../../services/coreTasks';

vi.mock('../../../services/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../../services/api')>()),
  listFixGroups: vi.fn(),
  getOperationResult: vi.fn(),
  getRepairPlanRows: vi.fn(),
  startRepairApply: vi.fn(),
}));

vi.mock('../../../services/coreTasks', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../../services/coreTasks')>()),
  listDefinitions: vi.fn(),
  startKind: vi.fn(),
  getRun: vi.fn(),
}));

const group: api.FixGroup = {
  id: 'authors',
  kind: 'books.fix.authors',
  title: 'Fix authors and narrators',
  summary: 'Author and narrator records',
  members: [
    { kind: 'books.repairs.author-id-repair' },
    { kind: 'books.maintenance.author-report', check_only: true },
    { kind: 'books.maintenance.merge-authors', fix_off: 'merges authors' },
    { kind: 'books.maintenance.rename-author', needs_input: 'needs a name' },
  ],
};

function row(): HTMLElement {
  return screen.getByTestId('fix-group-authors');
}

describe('FixLibraryCard', () => {
  beforeEach(() => {
    vi.mocked(api.listFixGroups).mockResolvedValue([group]);
    vi.mocked(coreTasks.listDefinitions).mockResolvedValue([
      {
        kind: 'books.repairs.author-id-repair',
        title: 'Repair author ids',
      } as coreTasks.TaskDefinitionWire,
    ]);
    vi.mocked(coreTasks.startKind).mockReset();
    vi.mocked(coreTasks.startKind).mockResolvedValue({ id: 'run-1' } as Awaited<
      ReturnType<typeof coreTasks.startKind>
    >);
    vi.mocked(coreTasks.getRun).mockResolvedValue({ id: 'run-1', state: 'succeeded' } as Awaited<
      ReturnType<typeof coreTasks.getRun>
    >);
    vi.mocked(api.getOperationResult).mockResolvedValue({
      result_data: {
        group: 'authors',
        mode: 'fix',
        members: [
          { kind: 'books.repairs.author-id-repair', run_id: 'plan-1', state: 'planned' },
          { kind: 'books.maintenance.author-report', run_id: 'r2', state: 'succeeded' },
        ],
      },
    } as unknown as Awaited<ReturnType<typeof api.getOperationResult>>);
    vi.mocked(api.getRepairPlanRows).mockResolvedValue({
      rows: [
        { row_id: 'a', risk: 'low' },
        { row_id: 'b', risk: 'review' },
      ],
    } as unknown as Awaited<ReturnType<typeof api.getRepairPlanRows>>);
    vi.mocked(api.startRepairApply).mockReset();
    vi.mocked(api.startRepairApply).mockResolvedValue(
      {} as Awaited<ReturnType<typeof api.startRepairApply>>
    );
  });

  it('defaults leave out fix-off and needs-input members', () => {
    expect(defaultFixMembers(group)).toEqual([
      'books.repairs.author-id-repair',
      'books.maintenance.author-report',
    ]);
  });

  it('Check starts a preview run with no member list', async () => {
    render(<FixLibraryCard />);
    await screen.findByText('Fix authors and narrators');
    fireEvent.click(within(row()).getByRole('button', { name: 'Check' }));
    await waitFor(() => expect(coreTasks.startKind).toHaveBeenCalled());
    expect(vi.mocked(coreTasks.startKind).mock.calls[0]).toEqual([
      'books.fix.authors',
      { mode: 'preview', params: undefined },
    ]);
  });

  it('Fix asks first, runs live, then applies only low-risk rows of the plans', async () => {
    render(<FixLibraryCard />);
    await screen.findByText('Fix authors and narrators');
    fireEvent.click(within(row()).getByRole('button', { name: 'Fix' }));
    expect(coreTasks.startKind).not.toHaveBeenCalled();
    fireEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Fix' }));
    await waitFor(() => expect(coreTasks.startKind).toHaveBeenCalled());
    expect(vi.mocked(coreTasks.startKind).mock.calls[0]).toEqual([
      'books.fix.authors',
      { mode: 'live', params: undefined },
    ]);

    const apply = await screen.findByRole('button', {
      name: /Apply low-risk rows from 1 fixer plan/,
    });
    expect(screen.getByText('Repair author ids')).toBeInTheDocument();
    fireEvent.click(apply);
    await waitFor(() => expect(api.startRepairApply).toHaveBeenCalled());
    expect(vi.mocked(api.startRepairApply).mock.calls[0]).toEqual([
      'author-id-repair',
      'plan-1',
      ['a'],
    ]);
  });

  it('Advanced ticks send the chosen members; needs-input members cannot be ticked', async () => {
    render(<FixLibraryCard />);
    await screen.findByText('Fix authors and narrators');
    fireEvent.click(within(row()).getByRole('button', { name: /Advanced/ }));
    const boxes = within(row()).getAllByRole('checkbox');
    expect(boxes).toHaveLength(4);
    expect(boxes[2]).not.toBeChecked();
    expect(boxes[3]).toBeDisabled();
    fireEvent.click(boxes[2]);
    fireEvent.click(within(row()).getByRole('button', { name: 'Fix' }));
    fireEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Fix' }));
    await waitFor(() => expect(coreTasks.startKind).toHaveBeenCalled());
    expect(vi.mocked(coreTasks.startKind).mock.calls[0][1]).toEqual({
      mode: 'live',
      params: {
        members: [
          'books.repairs.author-id-repair',
          'books.maintenance.author-report',
          'books.maintenance.merge-authors',
        ],
      },
    });
  });
});
