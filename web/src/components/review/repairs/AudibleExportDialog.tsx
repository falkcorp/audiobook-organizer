// file: web/src/components/review/repairs/AudibleExportDialog.tsx
// guid: 6fdc0478-b8ea-4f08-bb8e-c88f6db0bac4

/**
 * The params form of the Audible read-status import: the export file, and the
 * user whose listening state it is for. The user is never preselected, not even
 * to the person signed in: a wrong guess would write to someone's history.
 */

import { useEffect, useState, type ChangeEvent } from 'react';
import {
  Alert,
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  MenuItem,
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import { listAdminUsers } from '../../../services/coreIdentity';
import { errorText, isSystemAccount } from '../../users/userAccountParts';
import { readAudibleExport } from './audibleExport';

interface Props {
  onClose: () => void;
  onStart: (params: Record<string, unknown>) => void;
}

export function AudibleExportDialog({ onClose, onStart }: Props) {
  const [users, setUsers] = useState<Array<{ id: string; username: string }> | null>(null);
  const [usersError, setUsersError] = useState('');
  const [userId, setUserId] = useState('');
  const [file, setFile] = useState<{ name: string; items: unknown[] } | null>(null);
  const [fileError, setFileError] = useState('');

  useEffect(() => {
    let live = true;
    listAdminUsers().then(
      (all) => live && setUsers(all.filter((u) => u.status === 'active' && !isSystemAccount(u))),
      (err) => live && setUsersError(errorText(err, 'The users could not be loaded.'))
    );
    return () => {
      live = false;
    };
  }, []);

  const pickFile = async (e: ChangeEvent<HTMLInputElement>) => {
    const picked = e.target.files?.[0];
    // Cleared so that picking the same file again, after an edit, reads it again.
    e.target.value = '';
    if (!picked) return;
    setFile(null);
    setFileError('');
    try {
      setFile({ name: picked.name, items: readAudibleExport(await picked.text()) });
    } catch (err) {
      setFileError(errorText(err, 'The file could not be read.'));
    }
  };

  return (
    <Dialog open onClose={onClose} fullWidth maxWidth="sm">
      <DialogTitle>Import read status from Audible</DialogTitle>
      <DialogContent>
        <Stack spacing={2} sx={{ pt: 1 }}>
          <Typography variant="body2">
            This starts a trial that lists what would change. Nothing is written until you apply
            rows from it.
          </Typography>
          <Stack direction="row" spacing={2} sx={{ alignItems: 'center' }}>
            <Button component="label" variant="outlined" sx={{ flexShrink: 0 }}>
              Choose export
              <input
                hidden
                type="file"
                accept=".json,application/json"
                aria-label="Audible library export"
                onChange={(e) => void pickFile(e)}
              />
            </Button>
            <Typography variant="body2" color="text.secondary" sx={{ overflowWrap: 'anywhere' }}>
              {file
                ? `${file.name}: ${file.items.length} ${file.items.length === 1 ? 'title' : 'titles'}`
                : 'An Audible library export in JSON, with each title\'s listening status.'}
            </Typography>
          </Stack>
          {fileError && <Alert severity="error">{fileError}</Alert>}
          {usersError && <Alert severity="error">{usersError}</Alert>}
          <TextField
            select
            label="Import for"
            value={userId}
            onChange={(e) => setUserId(e.target.value)}
            disabled={!users}
            helperText="The user whose books are marked finished or in progress."
          >
            {(users ?? []).map((u) => (
              <MenuItem key={u.id} value={u.id}>
                {u.username}
              </MenuItem>
            ))}
          </TextField>
        </Stack>
      </DialogContent>
      <DialogActions>
        <Button onClick={onClose}>Cancel</Button>
        <Button
          variant="contained"
          disabled={!file || !userId}
          onClick={() => file && onStart({ target_user_id: userId, items: file.items })}
        >
          Start trial
        </Button>
      </DialogActions>
    </Dialog>
  );
}
