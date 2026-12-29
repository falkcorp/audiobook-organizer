// file: web/src/components/library/PendingScanList.tsx
// guid: c39002a7-8b1f-4403-8e73-1e0a260cf57a

import { useEffect, useState } from 'react';
import { Link as RouterLink } from 'react-router';
import {
  Alert,
  Button,
  Chip,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Stack,
  Typography,
} from '@mui/material';
import { BOOKS_PERMISSIONS } from '../../generated/permissions';
import { pagePaths, withQuery } from '../../lib/pagePaths';
import { useHasPermission } from '../../hooks/useLibraryPermission';
import { listPendingScans, retryPendingScan, type PendingPage } from '../../services/api';

export function PendingScanList() {
  const [open, setOpen] = useState(false);
  const [page, setPage] = useState<PendingPage>();
  const [history, setHistory] = useState<string[]>(['']);
  const [refresh, setRefresh] = useState(0);
  const [retrying, setRetrying] = useState('');
  const [error, setError] = useState('');
  const [retryError, setRetryError] = useState('');
  const canRetry = useHasPermission(BOOKS_PERMISSIONS.SCAN);
  const cursor = history[history.length - 1];
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    let timer: ReturnType<typeof setTimeout>;
    async function load() {
      try {
        const data = await listPendingScans(cursor, open ? 50 : 1, signal);
        if (signal.aborted) return;
        setPage(data);
        setError('');
        if (cursor && data.items.length === 0) setHistory(['']);
      } catch {
        if (!signal.aborted) setError('Could not load pending folders.');
      } finally {
        if (open && !signal.aborted) timer = setTimeout(load, 15000);
      }
    }
    void load();
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, [open, cursor, refresh]);
  async function retry(id: string) {
    setRetrying(id);
    setRetryError('');
    try {
      await retryPendingScan(id);
    } catch (e) {
      setRetryError(e instanceof Error ? e.message : 'Retry failed.');
    } finally {
      setRetrying('');
      setRefresh((n) => n + 1);
    }
  }
  function close() {
    setOpen(false);
    setHistory(['']);
    setRetryError('');
  }
  return (
    <>
      <Chip
        variant="outlined"
        sx={{ mb: 1 }}
        label={page ? `Pending scan (${page.total.toLocaleString()})` : 'Pending scan'}
        onClick={() => setOpen(true)}
      />
      <Dialog open={open} onClose={close} fullWidth maxWidth="md" aria-labelledby="pending-title">
        <DialogTitle id="pending-title">Pending scan</DialogTitle>
        <DialogContent dividers>
          <Stack spacing={2}>
            {error && <Alert severity="error">{error}</Alert>}
            {retryError && <Alert severity="warning">{retryError}</Alert>}
            {page && (
              <Typography color="text.secondary">
                {page.total.toLocaleString()} folders · {page.total_files.toLocaleString()} files
              </Typography>
            )}
            {page?.total === 0 && <Typography>No folders are waiting for processing.</Typography>}
            {page?.items.map((item) => (
              <Stack key={item.id} spacing={0.5} sx={{ overflowWrap: 'anywhere' }}>
                <Typography variant="subtitle1">
                  {item.title}
                  {item.author && ` — ${item.author}`}
                </Typography>
                <Typography variant="body2" color="text.secondary">
                  {item.folder}
                </Typography>
                <Typography variant="caption">
                  {item.file_count} files · {(item.total_bytes / 1048576).toFixed(1)} MiB · First
                  seen {new Date(item.first_seen).toLocaleString()} · Attempts {item.attempts}
                </Typography>
                <Stack direction="row" sx={{ alignItems: 'center' }} spacing={1}>
                  <Chip
                    size="small"
                    color={
                      item.state === 'failed'
                        ? 'error'
                        : item.state === 'processing'
                          ? 'info'
                          : 'default'
                    }
                    label={
                      item.state === 'failed'
                        ? 'Failed'
                        : item.state === 'processing'
                          ? 'Processing'
                          : 'Waiting for deep scan'
                    }
                  />
                  {item.state === 'failed' && canRetry && (
                    <Button disabled={!!retrying} onClick={() => void retry(item.id)}>
                      Retry
                    </Button>
                  )}
                </Stack>
                {item.state === 'failed' && (
                  <Typography color="error" variant="body2">
                    {item.last_error}
                  </Typography>
                )}
              </Stack>
            ))}
          </Stack>
        </DialogContent>
        <DialogActions>
          <Button component={RouterLink} to={withQuery(pagePaths.review, 'section=held')} sx={{ mr: 'auto' }}>
            Files left out of the library
          </Button>
          <Button
            disabled={history.length === 1}
            onClick={() => {
              setPage(undefined);
              setHistory((h) => h.slice(0, -1));
            }}
          >
            Previous
          </Button>
          <Button
            disabled={!page?.next}
            onClick={() => {
              if (page?.next) {
                setHistory((h) => [...h, page.next]);
                setPage(undefined);
              }
            }}
          >
            Next
          </Button>
          <Button onClick={close}>Close</Button>
        </DialogActions>
      </Dialog>
    </>
  );
}
