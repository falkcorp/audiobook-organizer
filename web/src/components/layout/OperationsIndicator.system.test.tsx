// file: web/src/components/layout/OperationsIndicator.system.test.tsx
// guid: 835d9c1c-6e1c-44b4-9ae0-dac661b40af0

// The bell lists the work a person started. The housekeeping the server runs
// on its own (integrations health, update checks, prunes) is a system run and
// lives in the Activity page's System section instead.

import { describe, it, expect, beforeEach, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import { ToastProvider } from '@mediacore/shell/testing';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { OperationsIndicator } from './OperationsIndicator';
import { useOperationsStore, type ActiveOperation } from '../../stores/useOperationsStore';
import { groupOperations } from '@mediacore/shell';
import { systemRunIds } from '../../utils/systemRuns';

vi.mock('../../services/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../services/api')>()),
  cancelOperation: vi.fn(),
}));
vi.mock('../../services/versionApi', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../services/versionApi')>()),
  getUndoPreflight: vi.fn(),
  revertOperation: vi.fn(),
}));
vi.mock('../OperationActivityPanel', () => ({
  OperationActivityPanel: () => null,
}));

function done(
  id: string,
  defId: string,
  name: string,
  notify: number,
  parent: string | null = null
): ActiveOperation {
  return {
    id,
    def_id: defId,
    type: defId,
    displayName: name,
    status: 'completed',
    progress: 1,
    total: 1,
    message: '',
    parent_id: parent,
    notify_level: notify,
    startedAt: Date.now() - 60_000,
    finishedAt: Date.now() - 30_000,
  } as ActiveOperation;
}

describe('OperationsIndicator system runs', () => {
  beforeEach(() => {
    localStorage.clear();
  });

  it('leaves system runs out of the bell and keeps a person run and its follow-on', async () => {
    const ops = [
      done('health', 'core.integrations.health', 'Probe integration health', 1),
      done('apply', 'metadata.batch-apply-cached', 'Apply Cached Metadata', 0),
      done(
        'asin',
        'metafetch.asin-backfill-books',
        'Backfill ASINs for just-applied books',
        1,
        'apply'
      ),
    ];
    useOperationsStore.setState({
      operations: Object.fromEntries(ops.map((o) => [o.id, o])),
      activeOperations: ops,
      groupedOperations: groupOperations(ops),
      alertOperations: ops.filter((o) => o.notify_level === 0),
      systemRunIds: systemRunIds(ops),
    });
    render(
      <MemoryRouter>
        <ToastProvider>
          <OperationsIndicator />
        </ToastProvider>
      </MemoryRouter>
    );
    await userEvent.click(screen.getByRole('button'));

    // The heading counts the two person runs only.
    await userEvent.click(screen.getByText('Completed (2)'));
    expect(screen.getByText(/Apply Cached Metadata/)).toBeInTheDocument();
    expect(screen.getByText(/Backfill ASINs for just-applied books/)).toBeInTheDocument();
    expect(screen.queryByText(/Probe integration health/)).not.toBeInTheDocument();
  });
});
