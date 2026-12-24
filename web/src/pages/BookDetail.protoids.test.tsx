// file: web/src/pages/BookDetail.protoids.test.tsx
// guid: 681cd424-8ceb-4b95-8941-6b98d151af00

/**
 * BOOKDETAIL-PROTO-READ: a book id that names an Object.prototype member
 * ("constructor") must be treated like any other id. Looked up in a plain
 * object it finds the inherited function, so the files and tags read as already
 * loaded and are never fetched.
 */

import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { BookDetail } from './BookDetail';
import * as api from '../services/api';

vi.mock('../services/api', async () => {
  const actual = await vi.importActual<typeof import('../services/api')>('../services/api');
  return {
    ...actual,
    getBook: vi.fn(),
    getBookVersions: vi.fn().mockResolvedValue([]),
    getBookFiles: vi.fn().mockResolvedValue({ files: [], count: 0 }),
    getBookSegments: vi.fn().mockResolvedValue([]),
    getBookTags: vi.fn().mockResolvedValue({ tags: {} }),
    getBookTagsDetailed: vi.fn().mockResolvedValue([]),
  };
});

function makeBook(id: string): api.Book {
  return {
    id,
    title: `Title of ${id}`,
    format: 'm4b',
    file_path: `/library/${id}/${id}.m4b`,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
  };
}

function renderAt(path: string) {
  render(
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route path="/library/:id" element={<BookDetail />} />
      </Routes>
    </MemoryRouter>
  );
}

describe('BookDetail with a book id that names an Object member', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(api.getBook).mockImplementation((id: string) => Promise.resolve(makeBook(id)));
    vi.mocked(api.getBookVersions).mockResolvedValue([]);
  });

  it('preloads the tags of the book in the URL', async () => {
    renderAt('/library/constructor');

    await waitFor(() => expect(api.getBookTags).toHaveBeenCalledWith('constructor'));
  });

  it('fetches the files and tags of another version when its tray is toggled', async () => {
    vi.mocked(api.getBookVersions).mockResolvedValue([makeBook('book-a'), makeBook('constructor')]);
    renderAt('/library/book-a?tab=files');

    // Each version lives in its own folder, so each has its own tray.
    const trays = await screen.findAllByTestId('format-tray-m4b');
    const tray = trays.find((t) =>
      t.firstElementChild?.textContent?.includes('constructor.m4b')
    ) as HTMLElement;
    fireEvent.click(tray.firstElementChild as HTMLElement);

    await waitFor(() => expect(api.getBookFiles).toHaveBeenCalledWith('constructor'));
    await waitFor(() => expect(api.getBookTags).toHaveBeenCalledWith('constructor'));
  });
});
