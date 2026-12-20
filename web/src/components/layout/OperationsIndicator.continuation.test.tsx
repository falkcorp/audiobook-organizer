// file: web/src/components/layout/OperationsIndicator.continuation.test.tsx
// guid: 2d4dd2ed-cfe5-43cb-8533-6e7f8c14df9d

// A run started by another run is still a row in the bell.
//
// books.library.scan-process drains the scan queue in batches, and each batch
// starts the next, so every batch after the first carries the previous batch
// as its parent. The popover dropped every row with a parent_id (meant for a
// group's members), so the running batch vanished from the list while the badge
// still counted it: "4" on the bell, a Pending section, and no Running row.

import { describe, it, expect, beforeEach, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import { setTestShellAppId, ToastProvider } from '@mediacore/shell/testing';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { OperationsIndicator } from './OperationsIndicator';
import { useOperationsStore, type ActiveOperation } from '../../stores/useOperationsStore';
import { groupOperations } from '@mediacore/shell';

vi.mock('../../services/api', async (importOriginal) => ({ ...(await importOriginal<typeof import('../../services/api')>()), cancelOperation: vi.fn() }));
vi.mock('../../services/versionApi', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../services/versionApi')>()),
  getUndoPreflight: vi.fn(),
  revertOperation: vi.fn(),
}));
vi.mock('../OperationActivityPanel', () => ({
  OperationActivityPanel: () => null,
}));

function batch(id: string, status: string, message: string, parent: string | null): ActiveOperation {
  return {
    id,
    def_id: 'library.scan-process',
    type: 'scan-process',
    displayName: 'Process pending scan folders',
    status,
    progress: status === 'completed' ? 200 : 10,
    total: 200,
    message,
    parent_id: parent,
  } as ActiveOperation;
}

describe('OperationsIndicator continuation runs', () => {
  beforeEach(() => {
    setTestShellAppId();
    localStorage.clear();
  });

  it('shows a running batch whose parent is the batch before it', async () => {
    const ops = [
      batch('run-1', 'completed', 'first batch done', null),
      batch('run-2', 'running', 'Processed 10 of 200 folders', 'run-1'),
    ];
    useOperationsStore.setState({
      operations: Object.fromEntries(ops.map((o) => [o.id, o])),
      activeOperations: ops,
      groupedOperations: groupOperations(ops),
      alertOperations: ops,
    });

    render(
      <MemoryRouter>
        <ToastProvider>
          <OperationsIndicator />
        </ToastProvider>
      </MemoryRouter>
    );
    await userEvent.click(screen.getByRole('button'));

    // The bell shows the scan's numeric progress. Only imports get message details.
    expect(screen.getByRole('progressbar')).toHaveAttribute('aria-valuenow', '5');
    expect(screen.getByText('Process pending scan folders')).toBeInTheDocument();
    expect(screen.getByText('10 / 200 (5%)')).toBeInTheDocument();
  });
});
