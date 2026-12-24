// file: web/src/pages/Library.linkAsVersions.test.tsx
// guid: 4d8b2e61-0a73-4f95-b1c6-9e3f7a5d2c08

/**
 * Library "Link as Versions": every live copy in the selection stays in the
 * library, linked to the one chosen to be listed. Nothing goes to the trash, and
 * a link that stops part-way says how far it got.
 */

import { render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { describe, it, expect, vi, beforeEach } from 'vitest';
import userEvent from '@testing-library/user-event';
import { Library } from './Library';
import { OperationTrackerProvider } from '../modules/books/activity/OperationTrackerProvider';
import * as api from '../services/api';
import { ToastProvider } from '../components/toast/ToastProvider';
import { useAppStore } from '@mediacore/shell';

vi.mock('../services/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../services/api')>();
  class ApiError extends Error {
    status: number;
    data?: unknown;
    constructor(message: string, status: number, data?: unknown) {
      super(message);
      this.name = 'ApiError';
      this.status = status;
      this.data = data;
    }
  }
  return {
    ...actual,
    ApiError,
    getOperationLogsTail: vi.fn().mockResolvedValue([]),
    getBooks: vi.fn().mockResolvedValue({
      items: [
        {
          id: 'id-1',
          title: 'Test Book',
          file_path: '/tmp/book.m4b',
          created_at: '2026-01-01T00:00:00Z',
          updated_at: '2026-01-01T00:00:00Z',
          author_name: 'Author',
        },
        {
          id: 'id-2',
          title: 'Second Book',
          file_path: '/tmp/book2.m4b',
          created_at: '2026-01-01T00:00:00Z',
          updated_at: '2026-01-01T00:00:00Z',
          author_name: 'Author',
        },
        {
          id: 'id-3',
          title: 'Trashed Book',
          file_path: '/tmp/book3.m4b',
          created_at: '2026-01-01T00:00:00Z',
          updated_at: '2026-01-01T00:00:00Z',
          author_name: 'Author',
          marked_for_deletion: true,
        },
      ],
      count: 3,
    }),
    searchBooks: vi.fn().mockResolvedValue({ items: [], count: 0 }),
    searchBooksPage: vi.fn().mockResolvedValue({ items: [], count: 0 }),
    getImportPaths: vi.fn().mockResolvedValue([]),
    countBooks: vi.fn().mockResolvedValue(2),
    getBookFacets: vi.fn().mockResolvedValue({ genres: [], languages: [] }),
    getAuthors: vi.fn().mockResolvedValue([]),
    getSeries: vi.fn().mockResolvedValue([]),
    getSystemStatus: vi.fn().mockResolvedValue({
      status: 'ok',
      library: { path: '/tmp', book_count: 2, total_size: 0 },
      import_paths: { book_count: 0, folder_count: 0, total_size: 0 },
      memory: {},
      runtime: {},
      operations: { recent: [] },
    }),
    getSoftDeletedBooks: vi.fn().mockResolvedValue({ items: [], count: 0 }),
    getUserColumnConfig: vi.fn().mockResolvedValue(null),
    saveUserColumnConfig: vi.fn().mockResolvedValue(undefined),
    listAllUserTags: vi.fn().mockResolvedValue([]),
    batchFetchCandidates: vi.fn().mockResolvedValue({ operation_id: 'op-1' }),
    batchWriteBackMetadata: vi.fn().mockResolvedValue({
      written: 1,
      written_files: 1,
      renamed: 1,
      failed: 0,
      errors: [],
    }),
    getOperationTimeline: vi.fn().mockResolvedValue([]),
    getActiveOperations: vi.fn().mockResolvedValue([]),
    getSavedFilterPresets: vi.fn().mockResolvedValue([]),
    saveSavedFilterPresets: vi.fn().mockResolvedValue(undefined),
    getScopedTagFacets: vi.fn().mockResolvedValue({ facets: [] }),
    linkBookVersion: vi.fn(),
    setPrimaryVersion: vi.fn(),
    pollOperationV2: vi.fn(),
    getOperationResult: vi.fn(),
    getBookFiles: vi.fn().mockResolvedValue({ files: [], count: 1 }),
    deleteBook: vi.fn(),
  };
});

async function openLinkDialog(selectIds: string[]) {
  const user = userEvent.setup();
  render(
    <MemoryRouter>
      <ToastProvider>
        <OperationTrackerProvider>
          <Library />
        </OperationTrackerProvider>
      </ToastProvider>
    </MemoryRouter>
  );
  // The grid renders rows as the query resolves; wait for every row so a
  // partial first paint cannot leave fewer than two books selected.
  await waitFor(
    () => {
      const labels = screen
        .getAllByRole('checkbox', { name: /select /i })
        .map((b) => b.getAttribute('aria-label') ?? '');
      for (const id of selectIds) {
        expect(labels.some((l) => l.includes(TITLES[id]))).toBe(true);
      }
    },
    { timeout: 8000 }
  );
  for (const box of screen.getAllByRole('checkbox', { name: /select /i })) {
    const label = box.getAttribute('aria-label') ?? '';
    if (selectIds.some((id) => label.includes(TITLES[id])) && !(box as HTMLInputElement).checked) {
      await user.click(box);
    }
  }
  await user.click(await screen.findByRole('button', { name: /link as versions/i }));
  const dialog = await screen.findByRole('dialog', { name: /link as versions/i });
  return { user, dialog };
}

const TITLES: Record<string, string> = {
  'id-1': 'Test Book',
  'id-2': 'Second Book',
  'id-3': 'Trashed Book',
};

async function clickLink(user: ReturnType<typeof userEvent.setup>, dialog: HTMLElement) {
  const confirm = Array.from(dialog.querySelectorAll('button')).find(
    (b) => b.textContent === 'Link'
  );
  await user.click(confirm as HTMLElement);
}

const lastToast = () => {
  const list = useAppStore.getState().notifications;
  return list[list.length - 1];
};

describe('link as versions', () => {
  beforeEach(() => {
    useAppStore.setState({ notifications: [] });
    vi.mocked(api.linkBookVersion).mockReset().mockResolvedValue(undefined);
    vi.mocked(api.setPrimaryVersion).mockReset().mockResolvedValue(undefined);
  });

  it('shows which copy is listed, with radios, and picks the first by default', async () => {
    const { dialog } = await openLinkDialog(['id-1', 'id-2']);
    expect(within(dialog).getAllByRole('radio')).toHaveLength(2);
    expect(within(dialog).getByRole('radio', { name: 'List Test Book' })).toBeChecked();
    expect(within(dialog).getAllByTestId('merge-kept-chip')).toHaveLength(1);
    expect(within(dialog).getByText('/tmp/book.m4b')).toBeInTheDocument();
    expect(await within(dialog).findByTestId('merge-keeper-summary')).toHaveTextContent(
      'Nothing goes to the trash'
    );
  });

  it('links the others to the chosen book, makes it the main one and reloads', async () => {
    const { user, dialog } = await openLinkDialog(['id-1', 'id-2']);
    await user.click(within(dialog).getByRole('radio', { name: 'List Second Book' }));
    const loadsBefore = vi.mocked(api.getBooks).mock.calls.length;
    await clickLink(user, dialog);
    await waitFor(() => expect(lastToast()?.severity).toBe('success'));
    expect(vi.mocked(api.linkBookVersion).mock.calls).toEqual([['id-2', 'id-1']]);
    expect(vi.mocked(api.setPrimaryVersion).mock.calls).toEqual([['id-2']]);
    expect(lastToast().message).toBe(
      'Linked 2 books as versions. "Second Book" is the listed one.'
    );
    await waitFor(() =>
      expect(screen.queryByRole('button', { name: /link as versions/i })).toBeNull()
    );
    expect(vi.mocked(api.getBooks).mock.calls.length).toBeGreaterThan(loadsBefore);
  });

  it('leaves trashed rows out of the dialog and the request', async () => {
    const { user, dialog } = await openLinkDialog(['id-1', 'id-2', 'id-3']);
    expect(within(dialog).getByTestId('merge-trashed-excluded')).toHaveTextContent(
      '1 selected book is in the trash and will not be linked.'
    );
    expect(within(dialog).getAllByRole('radio')).toHaveLength(2);
    await clickLink(user, dialog);
    await waitFor(() => expect(lastToast()?.severity).toBe('success'));
    expect(vi.mocked(api.linkBookVersion).mock.calls).toEqual([['id-1', 'id-2']]);
  });

  it('a refused link keeps the dialog open with the reason', async () => {
    vi.mocked(api.linkBookVersion).mockRejectedValue(
      new api.ApiError('audiobook id-2 is deleted; restore it first', 400)
    );
    const { user, dialog } = await openLinkDialog(['id-1', 'id-2']);
    await clickLink(user, dialog);
    await waitFor(() => expect(lastToast()?.severity).toBe('error'));
    expect(lastToast().message).toContain('Nothing was linked.');
    expect(lastToast().message).toContain('is deleted');
    expect(screen.getByRole('dialog', { name: /link as versions/i })).toBeInTheDocument();
    expect(vi.mocked(api.setPrimaryVersion)).not.toHaveBeenCalled();
  });

  it('says so when the books are linked but the main one could not be set', async () => {
    vi.mocked(api.setPrimaryVersion).mockRejectedValue(new api.ApiError('store busy', 500));
    const { user, dialog } = await openLinkDialog(['id-1', 'id-2']);
    await clickLink(user, dialog);
    await waitFor(() => expect(lastToast()?.severity).toBe('error'));
    expect(lastToast().message).toContain(
      'The books are linked, but the main one could not be set.'
    );
  });
});
