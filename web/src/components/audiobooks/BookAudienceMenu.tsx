// file: web/src/components/audiobooks/BookAudienceMenu.tsx
// guid: 073ed72f-9d72-42f8-9621-ac112f0c4858

import { useState } from 'react';
import { Button, Divider, ListItemText, Menu, MenuItem } from '@mui/material';
import { VisibilityOff as VisibilityOffIcon } from '@mui/icons-material';
import { setBookAudience, type BookAudienceChange } from '../../services/bookAudience';
import { useToast } from '../toast/ToastProvider';
import type { ContextMenuPosition } from '../common/contextMenu/useContextMenu';
import { ShareBooksDialog } from './ShareBooksDialog';

export interface BookAudienceMenuProps {
  /** The books the chosen change applies to. */
  bookIds: string[];
  /** Called after the server applied a change. */
  onChanged?: () => void;
  /** For a single book: who it is shared with now (pre-ticks the share dialog). */
  sharedWith?: string[];
  /**
   * Render no button: the menu is open at this point of the window while it is
   * set, for a right-click menu's Visibility item. onClose must clear it.
   */
  pointer?: { position: ContextMenuPosition | null; onClose: () => void };
}

const ACTIONS: { label: string; hint: string; change: BookAudienceChange }[] = [
  {
    label: 'Hide from others',
    hint: 'Only you will see these books, in the web UI and every Audiobookshelf app',
    change: { hidden_from_others: true },
  },
  {
    label: 'Show to others',
    hint: 'Undo a hide (explicit books still need you to allow the viewer)',
    change: { hidden_from_others: false },
  },
  {
    label: 'Mark explicit',
    hint: 'Hidden from users you have not allowed explicit content',
    change: { explicit: true },
  },
  {
    label: 'Mark not explicit',
    hint: 'Visible to everyone the book is not hidden from',
    change: { explicit: false },
  },
  {
    label: 'Use Audible explicit flag',
    hint: 'Drop your setting; the next Audible refresh decides',
    change: { reset_explicit: true },
  },
];

/**
 * The owner's visibility controls for one or more books. Render it only for a
 * caller who sees every book (content preferences' sees_everything); the
 * server refuses anyone else.
 */
export const BookAudienceMenu = ({
  bookIds,
  onChanged,
  sharedWith,
  pointer,
}: BookAudienceMenuProps) => {
  const [anchor, setAnchor] = useState<HTMLElement | null>(null);
  const [sharing, setSharing] = useState(false);
  const [busy, setBusy] = useState(false);
  const { toast } = useToast();

  const closeMenu = () => {
    setAnchor(null);
    pointer?.onClose();
  };

  const apply = async (label: string, change: BookAudienceChange) => {
    closeMenu();
    setSharing(false);
    setBusy(true);
    try {
      const res = await setBookAudience(bookIds, change);
      const missing = res.not_found.length ? `, ${res.not_found.length} not found` : '';
      toast(
        `${label}: ${res.updated} book${res.updated === 1 ? '' : 's'} updated${missing}.`,
        'success'
      );
      onChanged?.();
    } catch (err) {
      toast(`${label} failed: ${err instanceof Error ? err.message : String(err)}`, 'error');
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      {!pointer && (
        <Button
          size="small"
          variant="outlined"
          startIcon={<VisibilityOffIcon />}
          onClick={(e) => setAnchor(e.currentTarget)}
          disabled={busy || bookIds.length === 0 || bookIds.length > 1000}
          title="Who can see these books"
          aria-haspopup="menu"
        >
          Visibility
        </Button>
      )}
      <Menu
        {...(pointer
          ? {
              open: pointer.position !== null,
              anchorReference: 'anchorPosition' as const,
              anchorPosition: pointer.position ?? undefined,
            }
          : { open: anchor !== null, anchorEl: anchor })}
        onClose={closeMenu}
      >
        {ACTIONS.map((a, i) => [
          i === 2 ? <Divider key={`d${i}`} /> : null,
          <MenuItem key={a.label} onClick={() => void apply(a.label, a.change)}>
            <ListItemText primary={a.label} secondary={a.hint} />
          </MenuItem>,
        ])}
        <Divider />
        <MenuItem
          onClick={() => {
            closeMenu();
            setSharing(true);
          }}
        >
          <ListItemText
            primary="Share with…"
            secondary="Let chosen people see these books even when hidden or explicit"
          />
        </MenuItem>
      </Menu>
      <ShareBooksDialog
        key={sharing ? 'open' : 'closed'}
        open={sharing}
        bookCount={bookIds.length}
        currentShares={bookIds.length === 1 ? (sharedWith ?? []) : undefined}
        onClose={() => setSharing(false)}
        onApply={(label, change) => void apply(label, change)}
      />
    </>
  );
};
