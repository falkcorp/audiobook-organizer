// file: web/src/components/library/ManualImportDialog.test.tsx
// guid: 9774a716-9f66-4aae-8dbb-2875dbaae682

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, screen } from '@testing-library/react';
import { renderWithProviders } from '../../test/renderWithProviders';

const api = vi.hoisted(() => ({ startLibraryImport: vi.fn(), getOperationV2: vi.fn(), getOperationResult: vi.fn() }));
vi.mock('../../services/api', async (orig) => ({
  ...(await orig<typeof import('../../services/api')>()),
  ...api,
}));
vi.mock('../common/ServerFileBrowser', () => ({
  ServerFileBrowser: ({ onSelect }: { onSelect?: (p: string, isDir: boolean) => void }) => (
    <button onClick={() => onSelect?.('/downloads/Mara Quill', true)}>pick</button>
  ),
}));

import { ManualImportDialog } from './ManualImportDialog';

const props = () => ({ initialPath: '', onPath: vi.fn(), onClose: vi.fn(), onImported: vi.fn() });
const start = async () => {
  fireEvent.click(screen.getByRole('button', { name: 'Start import' }));
  await act(async () => {});
};
const tick = () => act(() => vi.advanceTimersByTimeAsync(2000));

describe('ManualImportDialog', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    Object.values(api).forEach((f) => f.mockReset());
    api.startLibraryImport.mockResolvedValue({ operation_id: 'run-1' });
    api.getOperationV2.mockResolvedValue({ id: 'run-1', status: 'completed' });
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it('imports the picked folder and says what came of it', async () => {
    api.getOperationV2.mockResolvedValueOnce({ id: 'run-1', status: 'running', progress_message: 'Reading tags' });
    api.getOperationResult.mockResolvedValue({
      result_data: {
        found: 4,
        imported: 1,
        already_in_library: 2,
        books_not_imported_copy: 1,
        books: [{ id: 'b1', title: 'Night Falls', path: '/downloads/Mara Quill/Night Falls' }],
        left_out: [{ folder: '/downloads/Mara Quill/Still Coming', kind: 'downloading', file_count: 2 }],
        files_left_out: 2,
        failed: 1,
        failed_sample: [{ file_path: '/downloads/x.mp3', stage: 'save', reason: 'disk full' }],
      },
    });
    const p = props();
    renderWithProviders(<ManualImportDialog {...p} />);
    fireEvent.click(screen.getByText('pick'));
    expect(p.onPath).toHaveBeenCalledWith('/downloads/Mara Quill');
    await start();
    expect(api.startLibraryImport).toHaveBeenCalledWith('/downloads/Mara Quill');
    await tick();
    expect(screen.getByText('Reading tags')).toBeInTheDocument();
    expect(p.onImported).not.toHaveBeenCalled();
    await tick();

    expect(screen.getByTestId('manual-import-result')).toHaveTextContent(
      '4 books found: 1 imported, 3 already in the library. 2 files left out, 1 failed.'
    );
    expect(screen.getByRole('link', { name: 'Night Falls' })).toHaveAttribute('href', '/books/library/b1');
    expect(screen.getByText('/downloads/Mara Quill/Still Coming (2 files)')).toBeInTheDocument();
    expect(screen.getByText(/Its download is not finished/)).toBeInTheDocument();
    expect(screen.getByText('/downloads/x.mp3: disk full')).toBeInTheDocument();
    expect(p.onImported).toHaveBeenCalledTimes(1);
    expect(p.onClose).not.toHaveBeenCalled();
  });

  it('shows why an import did not start and lets the path be changed', async () => {
    api.startLibraryImport.mockRejectedValue(new Error('path not allowed'));
    renderWithProviders(<ManualImportDialog {...props()} initialPath="/etc" />);
    await start();
    expect(screen.getByText('path not allowed')).toBeInTheDocument();
    expect(screen.getByLabelText(/absolute path/i)).toBeEnabled();
  });

  it('shows the error of a failed import beside what it did import', async () => {
    api.getOperationV2.mockResolvedValue({ id: 'run-1', status: 'failed', error_message: 'stopped early' });
    api.getOperationResult.mockResolvedValue({
      result_data: { found: 1, imported: 1, already_in_library: 0, books: [], left_out: [], files_left_out: 0 },
    });
    renderWithProviders(<ManualImportDialog {...props()} initialPath="/downloads" />);
    await start();
    await tick();
    expect(screen.getByText('stopped early')).toBeInTheDocument();
    expect(screen.getByTestId('manual-import-result')).toHaveTextContent('1 book found: 1 imported');
  });

  it('stops asking once it is closed', async () => {
    const { unmount } = renderWithProviders(<ManualImportDialog {...props()} initialPath="/downloads" />);
    await start();
    unmount();
    await vi.advanceTimersByTimeAsync(10000);
    expect(api.getOperationV2).not.toHaveBeenCalled();
  });
});
