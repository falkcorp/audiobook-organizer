// file: web/src/components/operations/RestoreOfferAction.tsx
// guid: 486f43fd-a5ab-4bdc-90ab-5b989a520603

import { useEffect, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  CircularProgress,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  TextField,
  Typography,
} from '@mui/material';
import {
  getRestorePreview,
  restoreToBeforeRun,
  type RestoreFileRevertFailure,
  type RestoreOffer,
  type RestorePreview,
} from '../../services/api';
import { fileRevertFailure, formatPointTime, restoreErrorMessage } from '../../utils/restoreOffer';
import { readRestoreOffer } from './restoreOfferCache';

type Phase =
  | { name: 'loading' }
  | { name: 'ready'; preview: RestorePreview }
  | { name: 'restarting' }
  | { name: 'refused'; message: string }
  | { name: 'revert-failed'; failure: RestoreFileRevertFailure };

interface RestoreDialogProps {
  opId: string;
  offer: RestoreOffer;
  onClose: () => void;
}

/** Previews the restore for run `opId` and submits it once its id is typed back. */
export function RestoreDialog({ opId, offer, onClose }: RestoreDialogProps) {
  const [phase, setPhase] = useState<Phase>({ name: 'loading' });
  const [typed, setTyped] = useState('');
  const [preview, setPreview] = useState<RestorePreview | null>(null);

  useEffect(() => {
    let cancelled = false;
    getRestorePreview(opId)
      .then((p) => {
        if (cancelled) return;
        setPreview(p);
        setPhase({ name: 'ready', preview: p });
      })
      .catch((err: unknown) => {
        if (!cancelled) setPhase({ name: 'refused', message: restoreErrorMessage(err) });
      });
    return () => {
      cancelled = true;
    };
  }, [opId]);

  const submit = async () => {
    setPhase({ name: 'restarting' });
    try {
      await restoreToBeforeRun(opId);
      // Accepted: the server restarts; the shell's reconnect overlay takes over.
    } catch (err: unknown) {
      const failure = fileRevertFailure(err);
      setPhase(
        failure
          ? { name: 'revert-failed', failure }
          : { name: 'refused', message: restoreErrorMessage(err) }
      );
    }
  };

  const restarting = phase.name === 'restarting';
  const time = formatPointTime(offer.taken_at);

  return (
    <Dialog
      open
      onClose={restarting ? undefined : onClose}
      onClick={(e) => e.stopPropagation()}
      aria-labelledby="restore-dialog-title"
      maxWidth="sm"
      fullWidth
    >
      <DialogTitle id="restore-dialog-title">Restore database to before this run</DialogTitle>
      <DialogContent>
        {phase.name === 'loading' && (
          <Box data-testid="restore-loading" sx={{ display: 'flex', alignItems: 'center', gap: 1 }}>
            <CircularProgress size={18} />
            <Typography variant="body2">Loading the restore preview...</Typography>
          </Box>
        )}

        {(phase.name === 'ready' || phase.name === 'revert-failed' || restarting) && preview && (
          <Box data-testid="restore-preview">
            <Typography variant="body2" sx={{ mb: 1 }}>
              {offer.reason ? `${offer.reason}. ` : ''}
              The restore point was taken {time ? `at ${time} (` : '('}
              {new Date(preview.taken_at).toLocaleString()}
              {')'}, before this run wrote anything.
            </Typography>
            {preview.has_file_changes && (
              <Typography variant="body2" sx={{ mb: 1 }} data-testid="restore-files-note">
                This run moved or retagged files. Those changes are reverted first; if any file
                cannot be put back, nothing is restored and the server does not restart.
              </Typography>
            )}
            {preview.other_runs.length > 0 ? (
              <Box data-testid="restore-other-runs" sx={{ mb: 1 }}>
                <Typography variant="body2" sx={{ color: 'warning.main' }}>
                  Restoring also undoes everything written since that point, including{' '}
                  {preview.other_runs.length} other{' '}
                  {preview.other_runs.length === 1 ? 'run' : 'runs'}:
                </Typography>
                <Box component="ul" sx={{ my: 0.5, pl: 3 }}>
                  {preview.other_runs.map((r) => (
                    <li key={r.id}>
                      <Typography variant="caption" sx={{ fontFamily: 'monospace' }}>
                        {r.kind} ({r.id}), started {new Date(r.started_at).toLocaleString()}
                      </Typography>
                    </li>
                  ))}
                </Box>
              </Box>
            ) : (
              <Typography variant="body2" sx={{ mb: 1 }} data-testid="restore-no-other-runs">
                No other run has written since that point.
              </Typography>
            )}
            <Typography variant="body2" sx={{ mb: 1 }}>
              Edits you made since then are also lost. The current database is kept aside, so the
              restore can be undone.
            </Typography>
          </Box>
        )}

        {phase.name === 'ready' && (
          <TextField
            autoFocus
            fullWidth
            size="small"
            margin="dense"
            label="Type the run id to confirm"
            helperText={opId}
            value={typed}
            onChange={(e) => setTyped(e.target.value)}
          />
        )}

        {restarting && (
          <Alert
            severity="info"
            icon={<CircularProgress size={18} />}
            data-testid="restore-restarting"
          >
            Restoring, the server will restart. This page reconnects by itself.
          </Alert>
        )}

        {phase.name === 'revert-failed' && (
          <Alert severity="error" data-testid="restore-revert-failed">
            <Typography variant="body2">
              {phase.failure.error}. Nothing was restored and the server did not restart.
              {phase.failure.pending
                ? ' The file revert is still running; try again once it ends.'
                : ''}
              {phase.failure.blocked ? ` Blocked: ${phase.failure.blocked}` : ''}
            </Typography>
            {(phase.failure.failures?.length ?? 0) > 0 && (
              <Box component="ul" sx={{ my: 0.5, pl: 3 }} data-testid="restore-failures">
                {phase.failure.failures!.map((id) => (
                  <li key={id}>
                    <Typography variant="caption" sx={{ fontFamily: 'monospace' }}>
                      {id}
                    </Typography>
                  </li>
                ))}
              </Box>
            )}
          </Alert>
        )}

        {phase.name === 'refused' && (
          <Alert severity="error" data-testid="restore-refused">
            {phase.message}
          </Alert>
        )}
      </DialogContent>
      <DialogActions>
        <Button onClick={onClose} disabled={restarting}>
          {restarting ? 'Close' : 'Cancel'}
        </Button>
        {phase.name === 'ready' && (
          <Button color="error" variant="contained" disabled={typed !== opId} onClick={submit}>
            Restore database
          </Button>
        )}
      </DialogActions>
    </Dialog>
  );
}

interface RestoreOfferActionProps {
  opId: string;
  /** `inline` is the Activity detail row; `compact` the small bell button. */
  variant?: 'inline' | 'compact';
}

/**
 * "Restore database to before this run (taken HH:MM)" for a finished run whose
 * stored result carries a restore offer. Renders nothing for a run without one.
 */
export default function RestoreOfferAction({ opId, variant = 'inline' }: RestoreOfferActionProps) {
  const [read, setRead] = useState<{ opId: string; offer: RestoreOffer | null } | null>(null);
  const [open, setOpen] = useState(false);

  useEffect(() => {
    let cancelled = false;
    readRestoreOffer(opId).then((offer) => {
      if (!cancelled) setRead({ opId, offer });
    });
    return () => {
      cancelled = true;
    };
  }, [opId]);

  const offer = read !== null && read.opId === opId ? read.offer : null;
  if (!offer) return null;
  const time = formatPointTime(offer.taken_at);
  const label = `Restore database to before this run${time ? ` (taken ${time})` : ''}`;

  return (
    <>
      <Button
        size="small"
        variant="outlined"
        color="error"
        data-testid="restore-offer-button"
        title={label}
        aria-label={label}
        sx={
          variant === 'compact'
            ? { textTransform: 'none', fontSize: '0.65rem', py: 0, minHeight: 20 }
            : { textTransform: 'none', mt: 1 }
        }
        onClick={(e) => {
          e.stopPropagation();
          e.preventDefault();
          setOpen(true);
        }}
      >
        {variant === 'compact' ? 'Restore' : label}
      </Button>
      {open && <RestoreDialog opId={opId} offer={offer} onClose={() => setOpen(false)} />}
    </>
  );
}
