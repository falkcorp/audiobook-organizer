// file: web/src/components/common/contextMenu/useBookListMenu.test.tsx
// guid: 7109b413-cd08-4498-aee2-6752f81fcb0b

import { fireEvent, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { vi, describe, it, expect } from 'vitest';
import { ToastProvider } from '../../toast/ToastProvider';
import { useBookListMenu, type BookMenuTarget } from './useBookListMenu';

vi.mock('../../../services/api');

const BOOKS: BookMenuTarget[] = [
  { id: 'b1', title: 'First', filePath: '/lib/first.m4b' },
  { id: 'b2', title: 'Second' },
];

function List({ onRemove }: { onRemove: (id: string) => void }) {
  const menu = useBookListMenu({
    extra: (b) => [{ key: 'rm', label: 'Remove from list', onClick: () => onRemove(b.id) }],
  });
  return (
    <ul>
      {BOOKS.map((b) => (
        <li key={b.id} data-testid={b.id} {...menu.rowProps(b)}>
          {b.title}
        </li>
      ))}
      {menu.menu}
    </ul>
  );
}

describe('useBookListMenu', () => {
  it('opens the menu for the row right-clicked, with the list’s own items', () => {
    const onRemove = vi.fn();
    render(
      <MemoryRouter>
        <ToastProvider>
          <List onRemove={onRemove} />
        </ToastProvider>
      </MemoryRouter>
    );
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
    fireEvent.contextMenu(screen.getByTestId('b2'), { button: 2, clientX: 5, clientY: 5 });
    expect(screen.getByRole('menuitem', { name: /Open book/ })).toHaveAttribute(
      'href',
      '/books/library/b2'
    );
    // b2 has no path, so no Copy path.
    expect(screen.queryByRole('menuitem', { name: /Copy path/ })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('menuitem', { name: 'Remove from list' }));
    expect(onRemove).toHaveBeenCalledWith('b2');
  });
});
