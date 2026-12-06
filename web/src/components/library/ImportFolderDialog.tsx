// file: web/src/components/library/ImportFolderDialog.tsx
// version: 1.0.0
// guid: 6b1e2f84-3c57-4d9a-a0e6-7f25c8d1b934
// last-edited: 2026-12-06

import { useState } from 'react';
import {
  Alert,
  Button,
  Checkbox,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  FormControlLabel,
  LinearProgress,
  TextField,
} from '@mui/material';
import { ServerFileBrowser } from '../common/ServerFileBrowser';
import * as api from '../../services/api';

export interface ImportFolderDialogProps {
  open: boolean;
  onClose: () => void;
  /** Called once the book exists; the dialog has already closed itself. */
  onImported: (result: api.ImportFolderResult) => void;
}

/**
 * Mount this only while it is open (the page renders it conditionally), so each
 * opening starts from an empty path, organize off, and no error.
 *
 * Import one server folder as ONE book (POST /import/folder). This is the route
 * for a multi-file download whose chapters each carry their own title tag, which
 * a scan would split into several books. Refusals stay in the dialog so the
 * user can pick another folder; the server's message says why (already in the
 * library, still downloading, audio in sub-folders, and so on).
 */
export function ImportFolderDialog({ open, onClose, onImported }: ImportFolderDialogProps) {
  const [folderPath, setFolderPath] = useState('');
  // Opt-in, like the Import Files dialog: an import never moves a file unless asked.
  const [organize, setOrganize] = useState(false);
  const [inProgress, setInProgress] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const handleClose = () => {
    if (!inProgress) onClose();
  };

  const handleImport = async () => {
    const path = folderPath.trim();
    if (!path) return;
    setInProgress(true);
    setError(null);
    try {
      const result = await api.importFolder(path, organize);
      onClose();
      onImported(result);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to import folder.');
    } finally {
      setInProgress(false);
    }
  };

  return (
    <Dialog open={open} onClose={handleClose} maxWidth="md" fullWidth>
      <DialogTitle>Import folder as one book</DialogTitle>
      <DialogContent>
        <Alert severity="info" sx={{ mb: 2 }}>
          Every audio file directly in the folder becomes one book, in chapter order. Files are not
          moved unless you tick organize.
        </Alert>
        <TextField
          fullWidth
          label="Folder path"
          value={folderPath}
          onChange={(e) => setFolderPath(e.target.value)}
          placeholder="/path/to/downloads/Book Title"
          disabled={inProgress}
          sx={{ mb: 2 }}
        />
        <ServerFileBrowser
          initialPath="/"
          showFiles
          allowDirSelect
          allowFileSelect={false}
          onSelect={(path, isDir) => {
            if (isDir) setFolderPath(path);
          }}
        />
        <FormControlLabel
          control={
            <Checkbox
              checked={organize}
              onChange={(e) => setOrganize(e.target.checked)}
              disabled={inProgress}
            />
          }
          label="Organize into library after import"
        />
        {inProgress && <LinearProgress sx={{ mt: 1 }} aria-label="Importing folder" />}
        {error && (
          <Alert severity="error" sx={{ mt: 2 }}>
            {error}
          </Alert>
        )}
      </DialogContent>
      <DialogActions>
        <Button onClick={handleClose} disabled={inProgress}>
          Cancel
        </Button>
        <Button
          variant="contained"
          onClick={handleImport}
          disabled={inProgress || !folderPath.trim()}
        >
          {inProgress ? 'Importing…' : 'Import'}
        </Button>
      </DialogActions>
    </Dialog>
  );
}
