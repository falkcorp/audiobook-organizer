// file: web/src/mobile/components.tsx
// guid: 89fc046b-247e-4605-a9e3-91b79bfefadf
//
// Shared pieces for the mobile screens: the loading/error/empty frame and a
// confirm dialog for destructive actions. On a phone a mis-tap is easy, so any
// action with no inverse (a dedup merge, a review "combine") goes through
// ConfirmDialog first. CoverThumb is a cover image that opens full screen
// when tapped.

import { useState, type ReactNode } from 'react';
import {
  Alert,
  Box,
  Button,
  CircularProgress,
  Dialog,
  DialogActions,
  DialogContent,
  DialogContentText,
  DialogTitle,
  Typography,
} from '@mui/material';
import type { SxProps, Theme } from '@mui/material/styles';
import { coverFullSizeUrl } from '../utils/coverUrl';

export function LoadFrame(props: {
  loading: boolean;
  error?: string;
  empty?: boolean;
  emptyText?: string;
  onRetry?: () => void;
  children: ReactNode;
}) {
  const { loading, error, empty, emptyText, onRetry, children } = props;
  if (error) {
    return (
      <Alert
        severity="error"
        action={
          onRetry ? (
            <Button color="inherit" size="small" onClick={onRetry}>
              Retry
            </Button>
          ) : undefined
        }
      >
        {error}
      </Alert>
    );
  }
  if (loading && empty) {
    return (
      <Box sx={{ display: 'flex', justifyContent: 'center', py: 6 }}>
        <CircularProgress aria-label="Loading" />
      </Box>
    );
  }
  if (empty) {
    return (
      <Typography color="text.secondary" sx={{ textAlign: 'center', py: 6 }}>
        {emptyText ?? 'Nothing here.'}
      </Typography>
    );
  }
  return <>{children}</>;
}

export function ConfirmDialog(props: {
  open: boolean;
  title: string;
  body: string;
  confirmLabel: string;
  onConfirm: () => void;
  onClose: () => void;
}) {
  const { open, title, body, confirmLabel, onConfirm, onClose } = props;
  return (
    <Dialog open={open} onClose={onClose} fullWidth>
      <DialogTitle>{title}</DialogTitle>
      <DialogContent>
        <DialogContentText>{body}</DialogContentText>
      </DialogContent>
      <DialogActions>
        <Button onClick={onClose}>Cancel</Button>
        <Button color="error" variant="contained" onClick={onConfirm}>
          {confirmLabel}
        </Button>
      </DialogActions>
    </Dialog>
  );
}

// A cover thumbnail that opens the image full screen on tap. The viewer fills
// the screen on a black backdrop with the whole image contained (no crop), at
// the provider's largest size where the URL encodes one, and a tap anywhere or
// Escape closes it. onError lets a caller swap in a placeholder when the image
// does not load (a book with no cover file answers 404).
export function CoverThumb(props: { src: string; label: string; sx?: SxProps<Theme>; onError?: () => void }) {
  const { src, label, sx, onError } = props;
  const [open, setOpen] = useState(false);
  return (
    <>
      <Box
        component="button"
        type="button"
        aria-label={`Enlarge ${label}`}
        onClick={() => setOpen(true)}
        sx={{
          p: 0,
          border: 0,
          background: 'none',
          cursor: 'zoom-in',
          flexShrink: 0,
          lineHeight: 0,
        }}
      >
        <Box component="img" src={src} alt="" sx={sx} onError={onError} />
      </Box>
      <Dialog
        open={open}
        onClose={() => setOpen(false)}
        fullScreen
        slotProps={{ paper: { sx: { bgcolor: 'common.black' } } }}
      >
        <Box
          role="button"
          aria-label="Close cover"
          onClick={() => setOpen(false)}
          sx={{
            width: '100%',
            height: '100%',
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'center',
            cursor: 'zoom-out',
            pt: 'env(safe-area-inset-top)',
            pb: 'env(safe-area-inset-bottom)',
          }}
        >
          <Box
            component="img"
            src={coverFullSizeUrl(src)}
            alt={label}
            sx={{ maxWidth: '100%', maxHeight: '100%', objectFit: 'contain' }}
          />
        </Box>
      </Dialog>
    </>
  );
}
