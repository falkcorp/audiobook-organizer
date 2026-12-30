// file: core/web/packages/ui-kit/src/components/contextMenu/ContextMenu.test.tsx
// guid: c5823527-5efc-44ba-9ccf-b1ac73fe7e90

import '@testing-library/jest-dom/vitest';
import { fireEvent, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { vi, describe, it, expect } from 'vitest';
import { ContextMenu, type ContextMenuItem } from './ContextMenu';
import { useContextMenu } from './useContextMenu';

function Row({ items }: { items: ContextMenuItem[] }) {
  const ctl = useContextMenu();
  return (
    <div data-testid="row" onContextMenu={(e) => ctl.openAt(e)}>
      Row
      <ContextMenu control={ctl} items={items} />
    </div>
  );
}

describe('ContextMenu', () => {
  it('renders the caller’s items, runs one and closes', async () => {
    const onRename = vi.fn();
    render(
      <MemoryRouter>
        <Row
          items={[
            { key: 'open', label: 'Open author page', to: '/books/authors/7' },
            { key: 'tab', label: 'Open in new tab', to: '/books/authors/7', newTab: true },
            { key: 'rename', label: 'Rename…', onClick: onRename },
            { key: 'gone', label: 'Delete…', disabled: true, danger: true, dividerBefore: true },
          ]}
        />
      </MemoryRouter>
    );
    fireEvent.contextMenu(screen.getByTestId('row'), { button: 2, clientX: 4, clientY: 4 });
    expect(screen.getByRole('menuitem', { name: 'Open author page' })).toHaveAttribute(
      'href',
      '/books/authors/7'
    );
    expect(screen.getByRole('menuitem', { name: 'Open in new tab' })).toHaveAttribute(
      'target',
      '_blank'
    );
    expect(screen.getByRole('menuitem', { name: 'Delete…' })).toHaveAttribute(
      'aria-disabled',
      'true'
    );
    expect(screen.getByText('Shift+right-click for the browser menu')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('menuitem', { name: 'Rename…' }));
    expect(onRename).toHaveBeenCalledOnce();
  });
});
