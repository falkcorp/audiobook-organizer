// file: web/src/components/audiobooks/ShareBooksDialog.tsx
// guid: d8ee7c6c-a641-4690-ba1f-b6dff8c7ac81

// The owner picks who may see hidden or explicit books (Book.SharedWith,
// server internal/audience). A share widens only that user's view. With one
// book the current shares are pre-ticked and Save writes the difference; with
// a selection the ticked users are added to, or taken off, every book.

import { useEffect, useMemo, useState } from 'react';
import {
  Alert,
  Button,
  Checkbox,
  CircularProgress,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  FormControlLabel,
  FormGroup,
  Typography,
} from '@mui/material';
import { listAdminUsers } from '../../services/coreIdentity';
import type { AdminUserSummary } from '../../services/api';
import type { BookAudienceChange } from '../../services/bookAudience';

export interface ShareBooksDialogProps {
  open: boolean;
  bookCount: number;
  /** The single book's current shares; undefined for a multi-book selection. */
  currentShares?: string[];
  onClose: () => void;
  onApply: (label: string, change: BookAudienceChange) => void;
}

const isShareable = (u: AdminUserSummary) =>
  u.status === 'active' &&
  !u.merged_into_user_id &&
  u.username !== '_system' &&
  !(u.roles ?? []).includes('admin');

export const ShareBooksDialog = ({
  open,
  bookCount,
  currentShares,
  onClose,
  onApply,
}: ShareBooksDialogProps) => {
  const [users, setUsers] = useState<AdminUserSummary[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const initial = useMemo(() => new Set(currentShares ?? []), [currentShares]);
  // The menu remounts the dialog each time it opens, so this starts fresh.
  const [picked, setPicked] = useState<Set<string>>(() => new Set(initial));

  useEffect(() => {
    if (!open) return;
    let live = true;
    listAdminUsers()
      .then((u) => {
        if (live) setUsers(u.filter(isShareable));
      })
      .catch((err: unknown) => {
        if (live) setError(err instanceof Error ? err.message : String(err));
      });
    return () => {
      live = false;
    };
  }, [open]);

  const toggle = (id: string, on: boolean) =>
    setPicked((s) => {
      const next = new Set(s);
      if (on) next.add(id);
      else next.delete(id);
      return next;
    });

  const single = currentShares !== undefined;
  const save = () => {
    const share = [...picked].filter((id) => !initial.has(id));
    const unshare = [...initial].filter((id) => !picked.has(id));
    onApply('Sharing', { share_with: share, unshare_with: unshare });
  };
  const nothingChanged =
    single && [...picked].every((id) => initial.has(id)) && picked.size === initial.size;

  return (
    <Dialog open={open} onClose={onClose} fullWidth maxWidth="xs">
      <DialogTitle>Share {bookCount === 1 ? 'this book' : `${bookCount} books`} with…</DialogTitle>
      <DialogContent>
        <Typography variant="body2" color="text.secondary" sx={{ mb: 1 }}>
          Ticked people see {bookCount === 1 ? 'it' : 'them'} even when hidden or explicit. Nobody
          else is affected. Admins already see every book.
        </Typography>
        {error && <Alert severity="error">{error}</Alert>}
        {!error && users === null && <CircularProgress size={24} />}
        {users?.length === 0 && (
          <Typography variant="body2">There are no other accounts to share with.</Typography>
        )}
        <FormGroup>
          {users?.map((u) => (
            <FormControlLabel
              key={u.id}
              control={
                <Checkbox checked={picked.has(u.id)} onChange={(_, on) => toggle(u.id, on)} />
              }
              label={u.username}
            />
          ))}
        </FormGroup>
      </DialogContent>
      <DialogActions>
        <Button onClick={onClose}>Cancel</Button>
        {single ? (
          <Button variant="contained" onClick={save} disabled={nothingChanged}>
            Save
          </Button>
        ) : (
          <>
            <Button
              onClick={() => onApply('Stop sharing', { unshare_with: [...picked] })}
              disabled={picked.size === 0}
            >
              Stop sharing
            </Button>
            <Button
              variant="contained"
              onClick={() => onApply('Sharing', { share_with: [...picked] })}
              disabled={picked.size === 0}
            >
              Share
            </Button>
          </>
        )}
      </DialogActions>
    </Dialog>
  );
};
