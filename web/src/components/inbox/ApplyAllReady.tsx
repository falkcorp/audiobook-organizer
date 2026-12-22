// file: web/src/components/inbox/ApplyAllReady.tsx
// guid: 84878e3a-320c-4db6-a13b-3f284db4ce49

import { useEffect, useRef, useState } from 'react';
import {
  Alert,
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogContentText,
  DialogTitle,
  Typography,
} from '@mui/material';
import { batchApplyFromCache, pollOperationV2 } from '../../services/api';
import { errorText } from '../../mobile/useLoad';
import { describeApplyResult, parseApplyResult } from '../../utils/applyResult';
import { collectReady, type ReadyMatches } from './applyReady';

type Phase =
  | { at: 'idle' }
  | { at: 'checking'; checked: number; total: number }
  | { at: 'confirm'; found: ReadyMatches }
  | { at: 'running'; n: number; message?: string }
  | { at: 'done'; ok: boolean; text: string };

const n = (v: number) => v.toLocaleString();

/**
 * "Apply all ready" for the Metadata section, the only section that has one: an
 * apply can be undone, a merge cannot. It lists what it would send before it
 * sends anything, and the server still refuses any match that changed since.
 */
export function ApplyAllReady(props: {
  exclude: ReadonlySet<string>;
  /** The run started: the section keeps showing even if its count reaches 0. */
  onStarted: () => void;
  onFinished: () => void;
}) {
  const { exclude, onStarted, onFinished } = props;
  const [phase, setPhase] = useState<Phase>({ at: 'idle' });
  const alive = useRef(new AbortController());
  useEffect(() => {
    const ctrl = new AbortController();
    alive.current = ctrl;
    return () => ctrl.abort();
  }, []);

  const guard = async (fn: (signal: AbortSignal) => Promise<void>) => {
    const signal = alive.current.signal;
    try {
      await fn(signal);
    } catch (e) {
      if (!signal.aborted) setPhase({ at: 'done', ok: false, text: errorText(e) });
    }
  };

  const check = () =>
    guard(async (signal) => {
      setPhase({ at: 'checking', checked: 0, total: 0 });
      const found = await collectReady(exclude, signal, (checked, total) => {
        if (!signal.aborted) setPhase({ at: 'checking', checked, total });
      });
      if (signal.aborted) return;
      setPhase(
        found.rows.length > 0
          ? { at: 'confirm', found }
          : {
              at: 'done',
              ok: false,
              text: `None of the ${n(found.checked)} matches passed every check, so each needs a look on its own.`,
            }
      );
    });

  const send = (found: ReadyMatches) =>
    guard(async (signal) => {
      const ids = found.rows.map((r) => r.book.id);
      setPhase({ at: 'running', n: ids.length });
      const { op_id } = await batchApplyFromCache(ids, undefined, found.pins);
      onStarted();
      const op = await pollOperationV2(
        op_id,
        (o) => {
          if (!signal.aborted) setPhase({ at: 'running', n: ids.length, message: o.progress_message ?? undefined });
        },
        2000,
        { signal }
      );
      const result = parseApplyResult(op.progress_message);
      const refused = op.progress_message?.split('; not applied: ')[1];
      const text = result
        ? `${describeApplyResult(result)}.${refused ? ` Not applied: ${refused}` : ''}`
        : op.error_message || `The run ${op.status}. See Activity for what it did.`;
      setPhase({ at: 'done', ok: op.status === 'completed' && (result?.applied ?? 0) > 0, text });
      onFinished();
    });

  const found = phase.at === 'confirm' ? phase.found : undefined;
  const count = found?.rows.length ?? 0;
  const busy = phase.at === 'checking' || phase.at === 'running';

  return (
    <>
      <Button
        variant="outlined"
        size="small"
        disabled={busy}
        onClick={() => void check()}
        sx={{ alignSelf: 'flex-start' }}
      >
        {phase.at === 'checking'
          ? `Checking ${n(phase.checked)} of ${n(phase.total)}…`
          : phase.at === 'running'
            ? `Applying ${n(phase.n)}…`
            : 'Apply all ready'}
      </Button>
      {phase.at === 'running' && phase.message && (
        <Typography variant="caption" color="text.secondary">
          {phase.message}
        </Typography>
      )}
      {phase.at === 'done' && (
        <Alert severity={phase.ok ? 'success' : 'warning'} onClose={() => setPhase({ at: 'idle' })}>
          {phase.text}
        </Alert>
      )}
      <Dialog open={!!found} onClose={() => setPhase({ at: 'idle' })} fullWidth>
        <DialogTitle>
          Apply {n(count)} match{count === 1 ? '' : 'es'}?
        </DialogTitle>
        <DialogContent>
          <DialogContentText component="div">
            For each of these the length agrees, and so does the ASIN or both the title and author.
            The title, series and ASIN take the match&apos;s values. The author stays, and other
            fields are filled only where they are empty. You can undo each book from its own page.
            <ul>
              {found?.rows.slice(0, 5).map((r) => (
                <li key={r.book.id}>{r.candidate?.title || r.book.title}</li>
              ))}
              {count > 5 && <li>and {n(count - 5)} more</li>}
            </ul>
            {found && found.checked < found.total && (
              <>
                This is the best {n(count)}. {n(found.total - found.checked)} more matches have not
                been checked yet; run it again afterwards.
              </>
            )}
          </DialogContentText>
        </DialogContent>
        <DialogActions>
          <Button onClick={() => setPhase({ at: 'idle' })}>Cancel</Button>
          <Button variant="contained" onClick={() => found && void send(found)}>
            Apply {n(count)}
          </Button>
        </DialogActions>
      </Dialog>
    </>
  );
}
