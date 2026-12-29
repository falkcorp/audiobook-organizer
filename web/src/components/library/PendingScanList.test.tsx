// file: web/src/components/library/PendingScanList.test.tsx
// guid: 7c3e1c4a-24f0-4abe-8c4f-51d1fd4f6090

import { it, expect, vi } from 'vitest';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { PendingScanList } from './PendingScanList';
import { retryPendingScan } from '../../services/api';
vi.mock('../../hooks/useLibraryPermission', () => ({ useHasPermission: () => true }));
vi.mock('../../services/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../services/api')>()),
  listPendingScans: vi.fn(async () => ({
    total: 3,
    total_files: 12,
    next: '',
    items: ['failed', 'pending', 'processing'].map((state) => ({
      state,
      id: state,
      title: 'Title',
      file_count: 4,
      total_bytes: 1024,
      attempts: 1,
      last_error: 'Read failed',
      first_seen: '2026-12-17',
    })),
  })),
  retryPendingScan: vi.fn(async () => {}),
}));
it('reports pending folders separately and retries only failed rows', async () => {
  render(<PendingScanList />, { wrapper: MemoryRouter });
  fireEvent.click(await screen.findByText('Pending scan (3)'));
  expect(await screen.findByText('Processing')).toBeTruthy();
  expect(screen.getByText('Waiting for deep scan')).toBeTruthy();
  expect(screen.getByText('Failed')).toBeTruthy();
  expect(screen.getByText('Read failed')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await waitFor(() => expect(retryPendingScan).toHaveBeenCalledWith('failed'));
  fireEvent.click(screen.getByRole('button', { name: 'Close' }));
});
