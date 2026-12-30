// file: core/web/packages/ui-kit/src/components/contextMenu/useContextMenu.ts
// guid: 10056871-e540-4253-b108-2e22e8873004
//
// App-wide right-click menus (todo UI-RIGHTCLICK). A list or row calls
// `openAt(event, target)` from its onContextMenu; the hook decides whether the
// browser keeps its own menu, works out where to put ours (the pointer, or the
// row itself when the menu key / Shift+F10 opened it), and hands an MUI Menu
// the props to sit there. The menu's items stay with the caller, so a book row
// shows the same BookRowMenu items it shows under its ⋮ button.
//
// When the browser keeps its menu (see keepNativeMenu):
//   - Shift held: the documented escape hatch, same as Google Docs.
//   - The click is in a text field, select or contenteditable: Paste, spelling
//     and the rest belong to the browser.
//   - The click is on a real link (<a href>): Open in new tab / Copy link.
//   - Text is selected inside the row: the user is about to Copy it.
//   - The element or an ancestor has data-native-contextmenu.

import { useCallback, useMemo, useState, type MouseEvent } from 'react';
import type { MenuProps } from '@mui/material';

export interface ContextMenuPosition {
  top: number;
  left: number;
}

const NATIVE_SELECTOR = [
  // A checkbox has nothing to paste or spell-check, and it is where the pointer
  // rests after ticking a row.
  'input:not([type="checkbox"]):not([type="radio"])',
  'textarea',
  'select',
  '[contenteditable=""]',
  '[contenteditable="true"]',
  '[contenteditable="plaintext-only"]',
  'a[href]',
  '[data-native-contextmenu]',
].join(',');

/** True when this right-click should get the browser's own menu, not ours. */
export function keepNativeMenu(
  e: Pick<MouseEvent, 'shiftKey' | 'target' | 'currentTarget'>
): boolean {
  if (e.shiftKey) return true;
  const target = e.target;
  if (target instanceof Element && target.closest(NATIVE_SELECTOR)) return true;
  const sel = typeof window !== 'undefined' ? window.getSelection?.() : null;
  if (sel && !sel.isCollapsed && sel.toString().trim() !== '') {
    const host = e.currentTarget;
    if (host instanceof Node && sel.anchorNode && host.contains(sel.anchorNode)) return true;
  }
  return false;
}

/**
 * Where the menu opens. A mouse right-click reports button 2 and the pointer.
 * The keyboard (the menu key, Shift+F10) fires contextmenu with button 0 and,
 * depending on the browser, 0,0 or the element's corner, so the menu would
 * land in the page's top-left corner. Anchor it under the row instead.
 */
export function menuPosition(
  e: Pick<MouseEvent, 'button' | 'clientX' | 'clientY' | 'currentTarget'>
): ContextMenuPosition {
  const fromKeyboard = e.button !== 2 || (e.clientX === 0 && e.clientY === 0);
  if (!fromKeyboard) return { top: e.clientY, left: e.clientX };
  const el = e.currentTarget;
  if (el instanceof Element) {
    const r = el.getBoundingClientRect();
    return { top: Math.round(r.top + Math.min(r.height, 32)), left: Math.round(r.left + 16) };
  }
  return { top: e.clientY, left: e.clientX };
}

interface State<T> {
  target: T;
  position: ContextMenuPosition;
  open: boolean;
}

export interface ContextMenuControl<T = unknown> {
  /** The row the menu was last opened for. Kept after close so a dialog the menu opened stays mounted. */
  target: T | undefined;
  open: boolean;
  position: ContextMenuPosition | null;
  /** Call from onContextMenu. Returns false when the browser menu was left alone. */
  openAt: (e: MouseEvent<HTMLElement>, target: T) => boolean;
  close: () => void;
  /** Spread onto an MUI <Menu>. */
  menuProps: Pick<
    MenuProps,
    'open' | 'onClose' | 'anchorReference' | 'anchorPosition' | 'slotProps'
  >;
}

export function useContextMenu<T = void>(): ContextMenuControl<T> {
  const [state, setState] = useState<State<T> | null>(null);

  const openAt = useCallback((e: MouseEvent<HTMLElement>, target: T) => {
    if (keepNativeMenu(e)) return false;
    e.preventDefault();
    // A row inside a row (a book inside a dupe cluster): the innermost wins.
    e.stopPropagation();
    setState({ target, position: menuPosition(e), open: true });
    return true;
  }, []);

  const close = useCallback(() => setState((s) => (s ? { ...s, open: false } : s)), []);

  const menuProps = useMemo<ContextMenuControl<T>['menuProps']>(
    () => ({
      open: Boolean(state?.open),
      onClose: close,
      anchorReference: 'anchorPosition',
      anchorPosition: state?.position,
      slotProps: {
        root: {
          // A right-click while our menu is open lands on the menu's invisible
          // backdrop, which would show the browser menu for nothing. Close ours
          // and replay the click on whatever is under the pointer, so it opens
          // that row's menu (or the browser's, by the same rules).
          onContextMenu: (ev: MouseEvent<HTMLElement>) => {
            const root = ev.currentTarget;
            if (ev.shiftKey) {
              close();
              return;
            }
            const inMenu =
              ev.target instanceof Node && root.querySelector('[role="menu"]')?.contains(ev.target);
            ev.preventDefault();
            close();
            if (inMenu) return;
            const { clientX, clientY } = ev;
            const under = document
              .elementsFromPoint?.(clientX, clientY)
              ?.find((el) => !root.contains(el));
            under?.dispatchEvent(
              new window.MouseEvent('contextmenu', {
                bubbles: true,
                cancelable: true,
                clientX,
                clientY,
                button: 2,
              })
            );
          },
        },
      },
    }),
    [state?.open, state?.position, close]
  );

  return {
    target: state?.target,
    open: Boolean(state?.open),
    position: state?.position ?? null,
    openAt,
    close,
    menuProps,
  };
}
