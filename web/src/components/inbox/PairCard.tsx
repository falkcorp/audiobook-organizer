// file: web/src/components/inbox/PairCard.tsx
// guid: d9a6a07c-193c-47f8-8056-5619217b406a
//
// One duplicate pair, both books with their facts. "Keep A" / "Keep B" link the
// pair into one version group with that book as primary (POST
// /dedup/candidates/:id/link with keep_id), confirmed first; "Not dupes" rejects
// the pair. The server's keep pick (chapters first, keep_choice.go) is starred
// with its reason.

import { useState } from 'react';
import { Box, Button, Card, CardActions, CardContent, Chip, Divider, Stack, Typography } from '@mui/material';
import {
  rejectDedupCandidate,
  type Book,
  type DedupCandidate,
  type DedupKeepSideFacts,
} from '../../services/api';
import { ConfirmDialog } from '../../mobile/components';
import { errorText } from '../../mobile/useLoad';
import { formatDuration } from '../../utils/mediaFormat';
import { mergePairAndWait } from '../../utils/mergeJobOutcome';
import { pairReason } from '../review/evidence/pairReason';
import { PairWhy } from '../review/evidence/PairWhy';
import { pairNeedsYou } from './needs';
import { NeedsYou } from './NeedsYou';
import { useInboxNav } from './useInboxNav';

function Side(props: {
  label: string;
  id: string;
  book?: Book | null;
  recommended?: boolean;
  facts?: DedupKeepSideFacts;
}) {
  const nav = useInboxNav();
  const { label, id, book, recommended, facts } = props;
  return (
    <Box
      role="button"
      tabIndex={0}
      onClick={() => nav.openBook(id)}
      sx={{ cursor: 'pointer', py: 0.5 }}
    >
      <Typography variant="overline" color={recommended ? 'primary' : 'text.secondary'}>
        {label}
        {recommended ? ' ★ keep' : ''}
      </Typography>
      {facts && (
        <Typography
          variant="body2"
          color={facts.content === 'm4b_with_chapters' ? 'success.main' : 'text.secondary'}
        >
          {facts.summary}
          {facts.in_library ? '' : ' · not in library'}
        </Typography>
      )}
      <Typography variant="subtitle1" sx={{ lineHeight: 1.3 }}>
        {book?.title ?? id}
      </Typography>
      <Typography variant="body2" color="text.secondary">
        {[
          book?.author_name,
          book?.narrator,
          book?.duration ? formatDuration(book.duration) : undefined,
          book?.format,
        ]
          .filter(Boolean)
          .join(' · ')}
      </Typography>
      {book?.file_path && (
        <Typography variant="caption" color="text.secondary" sx={{ wordBreak: 'break-all' }}>
          {book.file_path}
        </Typography>
      )}
    </Box>
  );
}

export function PairCard(props: {
  c: DedupCandidate;
  /** `goneId` is the book that was linked under the kept one, when one was. */
  onDone: (m: string, goneId?: string) => void;
  onError: (m: string) => void;
  onSkip: () => void;
}) {
  const { c, onDone, onError, onSkip } = props;
  const pick = c.keep?.held ? undefined : c.keep?.side;
  const [busy, setBusy] = useState(false);
  const [keep, setKeep] = useState<'a' | 'b'>();

  const needs = pairNeedsYou(c);
  const run = async (fn: () => Promise<void>, msg: string, goneId?: string) => {
    setBusy(true);
    try {
      await fn();
      onDone(msg, goneId);
    } catch (e) {
      onError(errorText(e));
    } finally {
      setBusy(false);
    }
  };
  const keepId = keep === 'a' ? c.entity_a_id : c.entity_b_id;
  const otherId = keep === 'a' ? c.entity_b_id : c.entity_a_id;
  const keepTitle = (keep === 'a' ? c.book_a?.title : c.book_b?.title) ?? keepId;

  return (
    <Card variant="outlined" data-testid={`pair-card-${c.id}`}>
      <CardContent sx={{ pb: 1 }}>
        <NeedsYou warn={needs.warn}>{needs.text}</NeedsYou>
        <Stack direction="row" spacing={1} sx={{ mb: 1 }}>
          <Chip size="small" label={pairReason(c)} />
          {c.band && <Chip size="small" variant="outlined" label={c.band} />}
          {c.layer !== 'exact' && c.similarity != null && (
            <Chip size="small" variant="outlined" label={`${Math.round(c.similarity * 100)}%`} />
          )}
        </Stack>
        <Side label="A" id={c.entity_a_id} book={c.book_a} recommended={pick === 'a'} facts={c.keep?.a} />
        <Divider sx={{ my: 1 }} />
        <Side label="B" id={c.entity_b_id} book={c.book_b} recommended={pick === 'b'} facts={c.keep?.b} />
        <PairWhy candidate={c} />
        {c.keep?.why && (
          <Typography variant="body2" color={c.keep.held ? 'warning.main' : 'text.secondary'} sx={{ mt: 0.5 }}>
            {c.keep.why}
          </Typography>
        )}
      </CardContent>
      <CardActions sx={{ flexWrap: 'wrap', gap: 1 }}>
        <Button variant="contained" disabled={busy} onClick={() => setKeep('a')}>
          Keep A
        </Button>
        <Button variant="contained" disabled={busy} onClick={() => setKeep('b')}>
          Keep B
        </Button>
        <Button
          disabled={busy}
          onClick={() => void run(() => rejectDedupCandidate(c.id), 'Marked not duplicates')}
        >
          Not dupes
        </Button>
        <Button disabled={busy} color="inherit" onClick={onSkip}>
          Skip
        </Button>
      </CardActions>
      <ConfirmDialog
        open={keep !== undefined}
        title="Link as versions?"
        body={`Both books become one version group with "${keepTitle}" as the primary. There is no one-tap undo.`}
        confirmLabel="Link"
        onClose={() => setKeep(undefined)}
        onConfirm={() => {
          setKeep(undefined);
          void run(async () => {
            await mergePairAndWait(c.id, keepId);
          }, 'Linked', otherId);
        }}
      />
    </Card>
  );
}
