// file: web/src/components/common/BookRowMenu.test.tsx
// guid: 4ed6fdba-cde6-4bf8-aa0e-28c236be7e6b

import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { vi, describe, it, expect, beforeEach } from 'vitest';
import * as api from '../../services/api';
import { ToastProvider } from '../toast/ToastProvider';
import { BookRowMenu, type BookRowMenuProps } from './BookRowMenu';

vi.mock('../../services/api');

function renderMenu(props: Partial<BookRowMenuProps> = {}) {
  const onChanged = vi.fn();
  render(
    <MemoryRouter>
      <ToastProvider>
        <BookRowMenu
          bookId="b1"
          title="Shadow Slave 7"
          filePath="/lib/a.m4a"
          onChanged={onChanged}
          {...props}
        />
      </ToastProvider>
    </MemoryRouter>
  );
  return { onChanged, user: userEvent.setup() };
}

async function openMenu(user: ReturnType<typeof userEvent.setup>) {
  await user.click(screen.getByRole('button', { name: 'Actions for Shadow Slave 7' }));
}

beforeEach(() => {
  vi.resetAllMocks();
});

describe('BookRowMenu', () => {
  it('lists every action, and Open book links to the book page', async () => {
    const { user } = renderMenu();
    await openMenu(user);
    for (const name of [
      /Open book/,
      /Open in new tab/,
      /Search metadata/,
      /Retry automatic search/,
      /No match/,
      /Copy path/,
      /Copy book id/,
    ]) {
      expect(screen.getByRole('menuitem', { name })).toBeInTheDocument();
    }
    expect(screen.getByRole('menuitem', { name: /Open book/ })).toHaveAttribute(
      'href',
      '/books/library/b1'
    );
  });

  it('leaves out hidden items, and Copy path when there is no path', async () => {
    const { user } = renderMenu({ hide: ['noMatch'], filePath: undefined });
    await openMenu(user);
    expect(screen.queryByRole('menuitem', { name: /No match/ })).not.toBeInTheDocument();
    expect(screen.queryByRole('menuitem', { name: /Copy path/ })).not.toBeInTheDocument();
  });

  it('retry forces a fresh provider search for this one book', async () => {
    vi.mocked(api.batchFetchCandidates).mockResolvedValue({
      operation_id: 'op1',
    } as api.BatchFetchStartResponse);
    const { user, onChanged } = renderMenu();
    await openMenu(user);
    await user.click(screen.getByRole('menuitem', { name: /Retry automatic search/ }));
    await waitFor(() => expect(onChanged).toHaveBeenCalledWith('retry', 'b1'));
    expect(api.batchFetchCandidates).toHaveBeenCalledWith({ book_ids: ['b1'], force: true });
  });

  it('a retry the server declines says so and reports no change', async () => {
    vi.mocked(api.batchFetchCandidates).mockResolvedValue({
      message: 'already running',
    } as api.BatchFetchStartResponse);
    const { user, onChanged } = renderMenu();
    await openMenu(user);
    await user.click(screen.getByRole('menuitem', { name: /Retry automatic search/ }));
    expect(await screen.findByText('already running')).toBeInTheDocument();
    expect(onChanged).not.toHaveBeenCalled();
  });

  it('No match marks the book', async () => {
    vi.mocked(api.markNoMatch).mockResolvedValue(undefined);
    const { user, onChanged } = renderMenu();
    await openMenu(user);
    await user.click(screen.getByRole('menuitem', { name: /No match/ }));
    await waitFor(() => expect(onChanged).toHaveBeenCalledWith('noMatch', 'b1'));
    expect(api.markNoMatch).toHaveBeenCalledWith('b1');
  });

  it('Search metadata loads the full book and opens the search dialog', async () => {
    vi.mocked(api.getBook).mockResolvedValue({ id: 'b1', title: 'Shadow Slave 7' } as api.Book);
    const { user } = renderMenu();
    await openMenu(user);
    await user.click(screen.getByRole('menuitem', { name: /Search metadata/ }));
    expect(await screen.findByRole('dialog')).toBeInTheDocument();
    expect(api.getBook).toHaveBeenCalledWith('b1');
  });

  it('a book that fails to load shows the error instead of an empty dialog', async () => {
    vi.mocked(api.getBook).mockRejectedValue(new Error('book vanished'));
    const { user } = renderMenu();
    await openMenu(user);
    await user.click(screen.getByRole('menuitem', { name: /Search metadata/ }));
    expect(await screen.findByText('book vanished')).toBeInTheDocument();
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });

  it('opening the menu does not click the row under it', async () => {
    const rowClick = vi.fn();
    const user = userEvent.setup();
    render(
      <MemoryRouter>
        <ToastProvider>
          <div onClick={rowClick}>
            <BookRowMenu bookId="b1" title="Shadow Slave 7" />
          </div>
        </ToastProvider>
      </MemoryRouter>
    );
    await openMenu(user);
    expect(rowClick).not.toHaveBeenCalled();
  });

  it("places a page's own items with the shared ones, Delete last, under a custom button name", async () => {
    const onEdit = vi.fn();
    const onDelete = vi.fn();
    renderMenu({
      buttonLabel: 'Book actions',
      extra: [
        { key: 'edit', label: 'Edit', section: 'top', onClick: onEdit },
        { key: 'delete', label: 'Delete', danger: true, onClick: onDelete },
      ],
    });
    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: 'Book actions' }));
    const names = screen.getAllByRole('menuitem').map((m) => m.textContent);
    expect(names[0]).toMatch(/Open book/);
    expect(names[1]).toBe('Open in new tab');
    expect(names[2]).toBe('Edit');
    expect(names[names.length - 1]).toBe('Delete');
    await user.click(screen.getByRole('menuitem', { name: 'Delete' }));
    expect(onDelete).toHaveBeenCalled();
    expect(onEdit).not.toHaveBeenCalled();
  });
});
