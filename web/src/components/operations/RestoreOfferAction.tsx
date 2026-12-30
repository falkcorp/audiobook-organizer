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
  type RestoreOffer,
  type RestorePreview,
  type RestoreRunFailure,
} from '../../services/api';
import { formatPointTime, restoreErrorMessage, restoreRunFailure } from '../../utils/restoreOffer';
import { readRestoreOffer } from './restoreOfferCache';

type Phase =
  | { name: 'loading' }
  | { name: 'ready'; preview: RestorePreview }
  | { name: 'restarting' }
  | { name: 'working' }
  | { name: 'refused'; message: string }
  | { name: 'run-failed'; failure: RestoreRunFailure };

interface RestoreDialogProps {
  opId: string;
  offer: RestoreOffer;
  onClose: () => void;
}

const files = (n: number) => `${n.toLocaleString()} ${n === 1 ? 'file' : 'files'}`;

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
      const started = await restoreToBeforeRun(opId);
      if (started.pending) setPhase({ name: 'working' });
      // Accepted: the server restarts; the shell's reconnect overlay takes over.
    } catch (err: unknown) {
      const failure = restoreRunFailure(err);
      setPhase(
        failure
          ? { name: 'run-failed', failure }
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

        {(phase.name === 'ready' || phase.name === 'run-failed' || restarting) && preview && (
          <Box data-testid="restore-preview">
            <Typography variant="body2" sx={{ mb: 1 }}>
              {offer.reason ? `${offer.reason}. ` : ''}
              The restore point was taken {time ? `at ${time} (` : '('}
              {new Date(preview.taken_at).toLocaleString()}
              {')'}, before this run wrote anything.
            </Typography>
            {preview.has_file_changes && (
              <Typography variant="body2" sx={{ mb: 1 }} data-testid="restore-files-note">
                {files(preview.files_to_move)} moved since then{' '}
                {preview.files_to_move === 1 ? 'goes' : 'go'} back first. If one cannot, nothing is
                restored and the server does not restart.
              </Typography>
            )}
            {preview.copies_left > 0 && (
              <Typography variant="body2" sx={{ mb: 1 }} data-testid="restore-copies-note">
                {files(preview.copies_left)} copied since then{' '}
                {preview.copies_left === 1 ? 'stays' : 'stay'} on disk; the originals are untouched.
              </Typography>
            )}
            {preview.files_missing > 0 && (
              <Box data-testid="restore-missing" sx={{ mb: 1 }}>
                <Typography variant="body2" sx={{ color: 'warning.main' }}>
                  {files(preview.files_missing)} deleted or replaced since then cannot be put back.
                  The restored library will list {preview.files_missing === 1 ? 'it' : 'them'}{' '}
                  without audio:
                </Typography>
                <Box component="ul" sx={{ my: 0.5, pl: 3, maxHeight: 160, overflow: 'auto' }}>
                  {preview.missing_paths.map((path) => (
                    <li key={path}>
                      <Typography variant="caption" sx={{ overflowWrap: 'anywhere' }}>
                        {path}
                      </Typography>
                    </li>
                  ))}
                </Box>
              </Box>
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

        {phase.name === 'working' && (
          <Alert severity="info" data-testid="restore-working">
            Files are still being put back. The server restarts by itself when that is done; if it
            cannot finish, nothing is restored and the job says why.
          </Alert>
        )}

        {phase.name === 'run-failed' && (
          <Alert severity="error" data-testid="restore-run-failed">
            <Typography variant="body2">
              {phase.failure.error}. Nothing was restored and the server did not restart.
              {phase.failure.blocked ? ` Try again when it ends: ${phase.failure.blocked}` : ''}
            </Typography>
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
          {restarting || phase.name === 'working' ? 'Close' : 'Cancel'}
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
