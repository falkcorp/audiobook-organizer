// file: web/src/components/inbox/NoteBar.tsx
// guid: 64c23ba9-7693-4654-8e1e-e033889cb117

import { Alert, Snackbar } from '@mui/material';

export interface Note {
  ok: boolean;
  text: string;
}

/**
 * What the last decision did. It floats at the bottom of the window, because the
 * card that was decided can be far below the top of the list. A failure stays until
 * it is closed.
 */
export function NoteBar({ note, onClose }: { note?: Note; onClose: () => void }) {
  if (!note) return null;
  return (
    <Snackbar
      key={note.text}
      open
      autoHideDuration={note.ok ? 6000 : null}
      onClose={(_, reason) => reason !== 'clickaway' && onClose()}
      anchorOrigin={{ vertical: 'bottom', horizontal: 'center' }}
      sx={{ bottom: { xs: 'calc(80px + env(safe-area-inset-bottom))', sm: 24 } }}
    >
      <Alert severity={note.ok ? 'success' : 'error'} variant="filled" onClose={onClose} sx={{ width: '100%' }}>
        {note.text}
      </Alert>
    </Snackbar>
  );
}
