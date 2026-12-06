// file: web/src/components/library/ImportFolderDialog.test.tsx
// version: 1.0.0
// guid: 0c7d3a95-e2b8-4f16-9d41-58a6b2e7c013
// last-edited: 2026-12-06

import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';
import { renderWithProviders } from '../../test/renderWithProviders';
import { ApiError } from '../../services/api';

const api = vi.hoisted(() => ({ importFolder: vi.fn() }));
vi.mock('../../services/api', async (orig) => ({
  ...(await orig<typeof import('../../services/api')>()),
  ...api,
}));
vi.mock('../common/ServerFileBrowser', () => ({
  ServerFileBrowser: ({ onSelect }: { onSelect?: (p: string, isDir: boolean) => void }) => (
    <button onClick={() => onSelect?.('/downloads/Some Book', true)}>pick folder</button>
  ),
}));

import { ImportFolderDialog } from './ImportFolderDialog';

describe('ImportFolderDialog', () => {
  beforeEach(() => {
    api.importFolder.mockReset();
  });

  it('imports the picked folder without organizing by default', async () => {
    const result = {
      id: 'b1',
      title: 'Some Book',
      folder_path: '/downloads/Some Book',
      file_count: 3,
      files: [],
      author_resolved: true,
    };
    api.importFolder.mockResolvedValue(result);
    const onClose = vi.fn();
    const onImported = vi.fn();
    renderWithProviders(<ImportFolderDialog open onClose={onClose} onImported={onImported} />);

    const importButton = screen.getByRole('button', { name: 'Import' });
    expect(importButton).toBeDisabled();
    fireEvent.click(screen.getByText('pick folder'));
    expect(screen.getByLabelText('Folder path')).toHaveValue('/downloads/Some Book');
    fireEvent.click(importButton);

    await waitFor(() => expect(onImported).toHaveBeenCalledWith(result));
    expect(api.importFolder).toHaveBeenCalledWith('/downloads/Some Book', false);
    expect(onClose).toHaveBeenCalled();
  });

  it('sends organize when ticked', async () => {
    api.importFolder.mockResolvedValue({
      id: 'b1',
      title: 't',
      folder_path: '/x',
      file_count: 1,
      files: [],
      author_resolved: true,
    });
    renderWithProviders(<ImportFolderDialog open onClose={vi.fn()} onImported={vi.fn()} />);
    fireEvent.change(screen.getByLabelText('Folder path'), { target: { value: '/x' } });
    fireEvent.click(screen.getByLabelText('Organize into library after import'));
    fireEvent.click(screen.getByRole('button', { name: 'Import' }));
    await waitFor(() => expect(api.importFolder).toHaveBeenCalledWith('/x', true));
  });

  it('keeps the dialog open and shows the server refusal', async () => {
    api.importFolder.mockImplementation(async () => {
      throw new ApiError('folder is still downloading', 409, { code: 'FOLDER_HELD' });
    });
    const onClose = vi.fn();
    const onImported = vi.fn();
    renderWithProviders(<ImportFolderDialog open onClose={onClose} onImported={onImported} />);
    fireEvent.change(screen.getByLabelText('Folder path'), { target: { value: '/x' } });
    fireEvent.click(screen.getByRole('button', { name: 'Import' }));

    expect(await screen.findByText('folder is still downloading')).toBeInTheDocument();
    expect(onClose).not.toHaveBeenCalled();
    expect(onImported).not.toHaveBeenCalled();
  });
});
