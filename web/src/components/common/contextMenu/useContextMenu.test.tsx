// file: web/src/components/common/contextMenu/useContextMenu.test.tsx
// guid: 8db71600-52f8-4137-b1a8-da4f501d1942

import { fireEvent, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { vi, describe, it, expect, beforeEach } from 'vitest';
import { useContextMenu } from '@mediacore/ui-kit';
import { ToastProvider } from '../../toast/ToastProvider';
import { BookRowMenu } from '../BookRowMenu';

vi.mock('../../../services/api');

function Row({ children }: { children?: React.ReactNode }) {
  const ctx = useContextMenu();
  return (
    <div data-testid="row" onContextMenu={(e) => ctx.openAt(e)}>
      <span data-testid="cell">Shadow Slave 7</span>
      <input data-testid="field" defaultValue="x" />
      <a data-testid="link" href="/elsewhere">
        author
      </a>
      <div data-testid="opt-out" data-native-contextmenu>
        <span data-testid="opt-out-child">raw</span>
      </div>
      {children}
      <BookRowMenu bookId="b1" title="Shadow Slave 7" context={ctx} />
    </div>
  );
}

function renderRow() {
  render(
    <MemoryRouter>
      <ToastProvider>
        <Row />
      </ToastProvider>
    </MemoryRouter>
  );
}

/** fireEvent returns false when a handler called preventDefault. */
function rightClick(el: Element, init: MouseEventInit = {}) {
  return fireEvent.contextMenu(el, { button: 2, clientX: 120, clientY: 80, ...init });
}

beforeEach(() => {
  window.getSelection()?.removeAllRanges();
});

describe('right-click menus', () => {
  it('right-click on a row opens the row menu and blocks the browser menu', () => {
    renderRow();
    const notCancelled = rightClick(screen.getByTestId('cell'));
    expect(notCancelled).toBe(false);
    expect(screen.getByRole('menuitem', { name: /Open book/ })).toBeInTheDocument();
    expect(screen.getByRole('menuitem', { name: /Open in new tab/ })).toHaveAttribute(
      'target',
      '_blank'
    );
    expect(screen.getByText('Shift+right-click for the browser menu')).toBeInTheDocument();
  });

  it.each([
    ['Shift held', 'cell', { shiftKey: true }],
    ['a text field', 'field', {}],
    ['a link', 'link', {}],
    ['an opted-out element', 'opt-out-child', {}],
  ])('%s keeps the browser menu', (_label, testId, init) => {
    renderRow();
    const notCancelled = rightClick(screen.getByTestId(testId), init);
    expect(notCancelled).toBe(true);
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
  });

  it('selected text inside the row keeps the browser menu, so Copy works', () => {
    renderRow();
    const cell = screen.getByTestId('cell');
    const range = document.createRange();
    range.selectNodeContents(cell);
    window.getSelection()!.addRange(range);
    expect(rightClick(cell)).toBe(true);
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
  });

  it('the ⋮ button menu has no Shift hint', () => {
    renderRow();
    fireEvent.click(screen.getByRole('button', { name: 'Actions for Shadow Slave 7' }));
    expect(screen.getByRole('menuitem', { name: /Open book/ })).toBeInTheDocument();
    expect(screen.queryByText('Shift+right-click for the browser menu')).not.toBeInTheDocument();
  });
});
