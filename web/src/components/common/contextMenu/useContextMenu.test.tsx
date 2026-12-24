// file: web/src/components/common/contextMenu/useContextMenu.test.tsx
// guid: 8db71600-52f8-4137-b1a8-da4f501d1942

import { fireEvent, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { vi, describe, it, expect, beforeEach } from 'vitest';
import { ToastProvider } from '../../toast/ToastProvider';
import { BookRowMenu } from '../BookRowMenu';
import { keepNativeMenu, menuPosition, useContextMenu } from './useContextMenu';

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

describe('menuPosition', () => {
  const el = document.createElement('div');
  el.getBoundingClientRect = () => ({
    top: 200,
    left: 50,
    height: 40,
    width: 300,
    bottom: 240,
    right: 350,
    x: 50,
    y: 200,
    toJSON: () => ({}),
  });

  it('uses the pointer for a mouse right-click', () => {
    expect(menuPosition({ button: 2, clientX: 10, clientY: 20, currentTarget: el })).toEqual({
      top: 20,
      left: 10,
    });
  });

  it('anchors to the row when the keyboard opened it (menu key, Shift+F10)', () => {
    expect(menuPosition({ button: 0, clientX: 0, clientY: 0, currentTarget: el })).toEqual({
      top: 232,
      left: 66,
    });
  });
});

describe('keepNativeMenu', () => {
  it('is false for a plain element', () => {
    const div = document.createElement('div');
    expect(keepNativeMenu({ shiftKey: false, target: div, currentTarget: div })).toBe(false);
  });

  it('is false on a checkbox, which has no use for the browser menu', () => {
    const box = document.createElement('input');
    box.type = 'checkbox';
    expect(keepNativeMenu({ shiftKey: false, target: box, currentTarget: box })).toBe(false);
  });
});
