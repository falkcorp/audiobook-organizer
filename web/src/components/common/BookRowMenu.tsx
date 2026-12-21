// file: web/src/components/common/BookRowMenu.tsx
// guid: b45994ad-0469-483c-a786-baec2404a34e
//
// The one set of actions every book row offers, wherever the row is: a review
// lane, the Library, a pair side in Dupes. Before this, each list offered its
// own few verbs and nothing else, so fixing a book you were looking at meant
// leaving the list, finding the book again on its own page and coming back
// (docs/plans/2026-12-21-review-and-library-usability.md §3).
//
// One list of items, so the right-click menu (todo UI-RIGHTCLICK) is the same
// menu opened at the pointer instead of under the ⋮ button: the row passes a
// `context` from useContextMenu() and calls its openAt from onContextMenu. A
// list that renders rows inline (no per-row component to hold a hook) keeps
// one control for the list and renders one BookRowMenu with `hideButton` for
// the row last right-clicked.

import { useCallback, useState, type MouseEvent, type ReactNode } from 'react';
import { Link as RouterLink } from 'react-router';
import {
  Divider,
  IconButton,
  ListItemIcon,
  ListItemText,
  Menu,
  MenuItem,
  Tooltip,
} from '@mui/material';
import type { SxProps, Theme } from '@mui/material/styles';
import MoreVertIcon from '@mui/icons-material/MoreVert';
import OpenInNewIcon from '@mui/icons-material/OpenInNew';
import LaunchIcon from '@mui/icons-material/Launch';
import SearchIcon from '@mui/icons-material/Search';
import RefreshIcon from '@mui/icons-material/Refresh';
import BlockIcon from '@mui/icons-material/Block';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import * as api from '../../services/api';
import { bookPath } from '../../lib/pagePaths';
import { useToast } from '../toast/ToastProvider';
import { MetadataSearchDialog } from '../audiobooks/MetadataSearchDialog';
import type { ContextMenuControl } from './contextMenu/useContextMenu';
import { ContextMenuHint } from './contextMenu/ContextMenuHint';

export type BookRowAction =
  'open' | 'openNewTab' | 'search' | 'retry' | 'noMatch' | 'copyPath' | 'copyId';

/** A page's own item (Library: Edit, Versions, Delete…), placed with the shared ones. */
export interface BookRowExtraItem {
  key: string;
  label: string;
  icon?: ReactNode;
  onClick: () => void;
  /** 'top' sits under Open book; 'bottom' (the default) after Copy, e.g. Delete. */
  section?: 'top' | 'bottom';
  danger?: boolean;
}

export interface BookRowMenuProps {
  bookId: string;
  /** Shown in the button's label so screen readers can tell rows apart. */
  title: string;
  /** The book's main file path, for "Copy path". Item hidden without it. */
  filePath?: string;
  /** Items to leave out on this row, e.g. 'noMatch' where it makes no sense. */
  hide?: readonly BookRowAction[];
  /**
   * Called after an action changed the book on the server (a metadata apply,
   * a refetch started, marked no match) so the list can reload the row.
   */
  onChanged?: (action: BookRowAction, bookId: string) => void;
  /**
   * Replace an item's built-in behaviour with the list's own, so a lane that
   * already tracks row state (the Metadata lane's reject, its search dialog,
   * its retry that clears a no-match mark first) keeps one code path per verb.
   */
  overrides?: Partial<Record<'search' | 'retry' | 'noMatch', () => void>>;
  extra?: readonly BookRowExtraItem[];
  /** Accessible name of the ⋮ button. Default "Actions for <title>". */
  buttonLabel?: string;
  buttonSx?: SxProps<Theme>;
  size?: 'small' | 'medium';
  /** The row's right-click control (useContextMenu). The menu opens at its position when it is open. */
  context?: Pick<ContextMenuControl<unknown>, 'open' | 'close' | 'menuProps'>;
  /** Render no ⋮ button: the menu only opens by right-click (a list's one shared menu). */
  hideButton?: boolean;
}

export function BookRowMenu({
  bookId,
  title,
  filePath,
  hide = [],
  onChanged,
  overrides = {},
  extra = [],
  buttonLabel,
  buttonSx,
  size = 'small',
  context,
  hideButton = false,
}: BookRowMenuProps) {
  const { toast } = useToast();
  const [anchor, setAnchor] = useState<HTMLElement | null>(null);
  const [searchBook, setSearchBook] = useState<api.Book | null>(null);
  const [busy, setBusy] = useState(false);

  const shown = (a: BookRowAction) => !hide.includes(a) && (a !== 'copyPath' || Boolean(filePath));

  const fromContext = Boolean(context?.open);
  const close = () => {
    setAnchor(null);
    context?.close();
  };

  const openSearch = useCallback(async () => {
    setBusy(true);
    try {
      // The dialog needs the full book (its fields prefill the query), and the
      // row usually holds only a summary.
      setSearchBook(await api.getBook(bookId));
    } catch (err) {
      toast(err instanceof Error ? err.message : 'Could not load the book.', 'error');
    } finally {
      setBusy(false);
    }
  }, [bookId, toast]);

  const retry = useCallback(async () => {
    setBusy(true);
    try {
      // force: without it a book the providers already answered "nothing" for
      // is served from the cache and the retry changes nothing.
      const resp = await api.batchFetchCandidates({ book_ids: [bookId], force: true });
      if (!resp.operation_id) {
        toast(resp.message ?? 'This book is already being fetched.', 'info');
        return;
      }
      toast(`Searching the providers again for "${title}". Watch the bell for the result.`, 'info');
      onChanged?.('retry', bookId);
    } catch (err) {
      toast(err instanceof Error ? err.message : 'Could not start the search.', 'error');
    } finally {
      setBusy(false);
    }
  }, [bookId, title, toast, onChanged]);

  const noMatch = useCallback(async () => {
    setBusy(true);
    try {
      await api.markNoMatch(bookId);
      toast(
        `"${title}" marked as no match. It won't be fetched or shown for review again.`,
        'info'
      );
      onChanged?.('noMatch', bookId);
    } catch (err) {
      toast(err instanceof Error ? err.message : 'Could not mark as no match.', 'error');
    } finally {
      setBusy(false);
    }
  }, [bookId, title, toast, onChanged]);

  const copy = useCallback(
    async (text: string, what: string) => {
      try {
        await navigator.clipboard.writeText(text);
        toast(`Copied the ${what}.`, 'success');
      } catch {
        toast(`Could not copy the ${what}.`, 'error');
      }
    },
    [toast]
  );

  const run = (fn: () => void | Promise<void>) => () => {
    close();
    void fn();
  };

  const extras = (section: 'top' | 'bottom') =>
    extra
      .filter((x) => (x.section ?? 'bottom') === section)
      .map((x) => (
        <MenuItem
          key={x.key}
          onClick={run(x.onClick)}
          sx={x.danger ? { color: 'error.main' } : undefined}
        >
          {x.icon && (
            <ListItemIcon sx={x.danger ? { color: 'error.main' } : undefined}>
              {x.icon}
            </ListItemIcon>
          )}
          <ListItemText>{x.label}</ListItemText>
        </MenuItem>
      ));
  const bottom = extras('bottom');

  return (
    <>
      {!hideButton && (
        <Tooltip title="Actions for this book">
          <span>
            <IconButton
              size={size}
              aria-label={buttonLabel ?? `Actions for ${title}`}
              sx={buttonSx}
              aria-haspopup="menu"
              disabled={busy}
              onClick={(e: MouseEvent<HTMLElement>) => {
                // Rows expand or select on click; opening the menu must not.
                e.stopPropagation();
                setAnchor(e.currentTarget);
              }}
            >
              <MoreVertIcon fontSize="small" />
            </IconButton>
          </span>
        </Tooltip>
      )}
      <Menu
        {...(fromContext && context
          ? { ...context.menuProps, onClose: close }
          : { anchorEl: anchor, open: Boolean(anchor), onClose: close })}
        onClick={(e) => e.stopPropagation()}
        // The row's own onContextMenu must not see a right-click inside the menu.
        onContextMenu={(e) => e.stopPropagation()}
      >
        {shown('open') && (
          <MenuItem component={RouterLink} to={bookPath(bookId)} onClick={close}>
            <ListItemIcon>
              <OpenInNewIcon fontSize="small" />
            </ListItemIcon>
            <ListItemText>Open book</ListItemText>
          </MenuItem>
        )}
        {shown('openNewTab') && (
          // Rows are click targets, not links, so taking over the right-click
          // would otherwise lose the browser's "Open in new tab".
          <MenuItem
            component={RouterLink}
            to={bookPath(bookId)}
            target="_blank"
            rel="noopener"
            onClick={close}
          >
            <ListItemIcon>
              <LaunchIcon fontSize="small" />
            </ListItemIcon>
            <ListItemText>Open in new tab</ListItemText>
          </MenuItem>
        )}
        {extras('top')}
        {shown('search') && (
          <MenuItem onClick={run(overrides.search ?? openSearch)}>
            <ListItemIcon>
              <SearchIcon fontSize="small" />
            </ListItemIcon>
            <ListItemText secondary="Your own title, author or ASIN">Search metadata…</ListItemText>
          </MenuItem>
        )}
        {shown('retry') && (
          <MenuItem onClick={run(overrides.retry ?? retry)}>
            <ListItemIcon>
              <RefreshIcon fontSize="small" />
            </ListItemIcon>
            <ListItemText secondary="Ask the providers again now">
              Retry automatic search
            </ListItemText>
          </MenuItem>
        )}
        {shown('noMatch') && (
          <MenuItem onClick={run(overrides.noMatch ?? noMatch)}>
            <ListItemIcon>
              <BlockIcon fontSize="small" />
            </ListItemIcon>
            <ListItemText secondary="Keep the current metadata, stop asking">No match</ListItemText>
          </MenuItem>
        )}
        {shown('copyPath') && (
          <MenuItem onClick={run(() => copy(filePath!, 'path'))}>
            <ListItemIcon>
              <ContentCopyIcon fontSize="small" />
            </ListItemIcon>
            <ListItemText>Copy path</ListItemText>
          </MenuItem>
        )}
        {shown('copyId') && (
          <MenuItem onClick={run(() => copy(bookId, 'book id'))}>
            <ListItemIcon>
              <ContentCopyIcon fontSize="small" />
            </ListItemIcon>
            <ListItemText>Copy book id</ListItemText>
          </MenuItem>
        )}
        {bottom.length > 0 && [<Divider key="extra-divider" />, ...bottom]}
        {fromContext && <ContextMenuHint />}
      </Menu>
      {searchBook && (
        <MetadataSearchDialog
          open
          book={searchBook}
          onClose={() => setSearchBook(null)}
          onApplied={() => {
            // Fires when the background apply FINISHES, after the dialog has
            // closed itself; closing here could close a later search.
            onChanged?.('search', bookId);
          }}
          toast={toast}
        />
      )}
    </>
  );
}
