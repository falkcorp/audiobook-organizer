// file: web/src/components/common/contextMenu/useBookListMenu.tsx
// guid: d660e847-ca14-4ce2-a04f-720adc8a1446
//
// Right-click for a list of books whose rows are inline JSX (a table body
// mapped from an array), so no row can hold its own hook. The list keeps one
// control; each row spreads `rowProps(book)`; `menu` is one BookRowMenu,
// without a ⋮ button, for the row last right-clicked. The row's own ⋮ button
// is a plain BookRowMenu given the same `extra`, so both show the same items.

import { useCallback, type MouseEvent, type ReactNode } from 'react';
import { BookRowMenu, type BookRowAction, type BookRowExtraItem } from '../BookRowMenu';
import { useContextMenu } from '@mediacore/ui-kit';

export interface BookMenuTarget {
  id: string;
  title: string;
  filePath?: string;
}

export interface BookListMenuOptions {
  /** The list's own items for this book (Remove from collection…). */
  extra?: (book: BookMenuTarget) => readonly BookRowExtraItem[];
  hide?: readonly BookRowAction[];
  onChanged?: (action: BookRowAction, bookId: string) => void;
}

export function useBookListMenu(opts: BookListMenuOptions = {}): {
  rowProps: (book: BookMenuTarget) => { onContextMenu: (e: MouseEvent<HTMLElement>) => void };
  menu: ReactNode;
} {
  const ctl = useContextMenu<BookMenuTarget>();
  const { openAt } = ctl;
  const rowProps = useCallback(
    (book: BookMenuTarget) => ({
      onContextMenu: (e: MouseEvent<HTMLElement>) => {
        openAt(e, book);
      },
    }),
    [openAt]
  );
  const t = ctl.target;
  const menu = t ? (
    <BookRowMenu
      key={t.id}
      hideButton
      context={ctl}
      bookId={t.id}
      title={t.title}
      filePath={t.filePath}
      hide={opts.hide}
      onChanged={opts.onChanged}
      extra={opts.extra?.(t)}
    />
  ) : null;
  return { rowProps, menu };
}
