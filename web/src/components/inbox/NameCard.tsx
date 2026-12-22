// file: web/src/components/inbox/NameCard.tsx
// guid: 0b9d07ed-44e9-4401-8848-c186727e1818

import { useEffect, useRef, useState } from 'react';
import { Link as RouterLink } from 'react-router';
import { Box, Button, Card, CardActions, CardContent, Chip, Stack, Typography } from '@mui/material';
import { mergeAuthors, mergeSeriesGroup, pollOperationV2 } from '../../services/api';
import { pagePaths, withQuery } from '../../lib/pagePaths';
import { ConfirmDialog } from '../../mobile/components';
import { errorText } from '../../mobile/useLoad';
import type { NameEntry, NameGroup } from './names';
import { NeedsYou } from './NeedsYou';

function Entry({ e, keep }: { e: NameEntry; keep?: boolean }) {
  return (
    <Box>
      <Typography variant="body1" sx={{ fontWeight: keep ? 600 : 400, wordBreak: 'break-word' }}>
        {e.name}
        {keep ? ' ★ keep' : ''}
      </Typography>
      {e.detail && (
        <Typography variant="caption" color="text.secondary">
          {e.detail}
        </Typography>
      )}
    </Box>
  );
}

/** One group of author or series names that look like the same thing, with a merge. */
export function NameCard(props: {
  group: NameGroup;
  onDone: (msg: string) => void;
  onError: (msg: string) => void;
  onSkip: () => void;
}) {
  const { group: g, onDone, onError, onSkip } = props;
  const [confirm, setConfirm] = useState(false);
  const [busy, setBusy] = useState(false);
  const alive = useRef(new AbortController());
  useEffect(() => {
    const ctrl = new AbortController();
    alive.current = ctrl;
    return () => ctrl.abort();
  }, []);
  const noun = g.kind === 'author' ? 'author' : 'series';

  const merge = async () => {
    const signal = alive.current.signal;
    setBusy(true);
    try {
      const ids = g.merge.map((m) => m.id);
      const op = g.kind === 'author' ? await mergeAuthors(g.keep.id, ids) : await mergeSeriesGroup(g.keep.id, ids);
      const end = await pollOperationV2(op.id, undefined, 1500, { signal });
      if (end.status !== 'completed') {
        throw new Error(end.error_message || end.progress_message || `The merge ${end.status}.`);
      }
      onDone(`Merged ${g.merge.length} name${g.merge.length === 1 ? '' : 's'} into "${g.keep.name}".`);
    } catch (e) {
      if (!signal.aborted) onError(errorText(e));
    } finally {
      if (!signal.aborted) setBusy(false);
    }
  };

  const open = withQuery(
    pagePaths.review,
    g.kind === 'author' ? `lane=authors&author=${g.keep.id}` : 'lane=authors&view=series'
  );
  return (
    <Card variant="outlined" data-testid={`name-card-${g.key}`}>
      <CardContent sx={{ pb: 1 }}>
        <NeedsYou warn={g.doubtful}>
          {g.doubtful
            ? `These ${noun} names look alike, but the names alone do not prove they are one. A merge cannot be undone, so you decide.`
            : `These look like one ${noun} written differently. A merge cannot be undone, so it waits for your OK.`}
        </NeedsYou>
        <Stack direction="row" spacing={1} sx={{ mb: 1 }}>
          <Chip size="small" label={g.kind === 'author' ? 'Author' : 'Series'} />
          {g.bookCount !== undefined && (
            <Chip size="small" variant="outlined" label={`${g.bookCount} book${g.bookCount === 1 ? '' : 's'}`} />
          )}
        </Stack>
        <Stack spacing={0.5}>
          <Entry e={g.keep} keep />
          {g.merge.map((m) => (
            <Entry key={m.id} e={m} />
          ))}
        </Stack>
        <Typography variant="caption" color="text.secondary" component="div" sx={{ fontWeight: 600, mt: 1 }}>
          Why these names
        </Typography>
        <Box component="ul" sx={{ m: 0, pl: 2.5 }}>
          {g.why.map((line) => (
            <Typography key={line} component="li" variant="body2">
              {line}
            </Typography>
          ))}
        </Box>
      </CardContent>
      <CardActions sx={{ flexWrap: 'wrap', gap: 1 }}>
        <Button variant="contained" disabled={busy} onClick={() => setConfirm(true)}>
          {busy ? 'Merging…' : 'Merge'}
        </Button>
        <Button disabled={busy} color="inherit" onClick={onSkip}>
          Skip
        </Button>
        <Button component={RouterLink} to={open}>
          Open in Authors & series
        </Button>
      </CardActions>
      <ConfirmDialog
        open={confirm}
        title={`Merge into "${g.keep.name}"?`}
        body={`${g.merge.map((m) => `"${m.name}"`).join(', ')} will be folded into "${g.keep.name}", and their books move with them. This cannot be undone.`}
        confirmLabel="Merge"
        onClose={() => setConfirm(false)}
        onConfirm={() => {
          setConfirm(false);
          void merge();
        }}
      />
    </Card>
  );
}
