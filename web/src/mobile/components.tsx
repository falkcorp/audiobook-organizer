// file: web/src/mobile/components.tsx
// version: 1.0.0
// guid: 89fc046b-247e-4605-a9e3-91b79bfefadf
// last-edited: 2026-12-06
//
// Shared pieces for the mobile screens: the loading/error/empty frame and a
// confirm dialog for destructive actions. On a phone a mis-tap is easy, so any
// action with no inverse (a dedup merge, a review "combine") goes through
// ConfirmDialog first.

import type { ReactNode } from 'react';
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
