// file: web/src/mobile/screens/MobileDedup.tsx
// guid: 54839963-34ef-43dd-b8fa-270b1922db12
//
// Pending book dedup pairs, one card per pair with both books side by side
// (stacked on a phone). "Keep A" / "Keep B" link the pair into one version
// group with that book as primary (POST /dedup/candidates/:id/link with
// keep_id); "Not dupes" rejects the pair. Linking is confirmed first. The
// "all matching" bulk verbs are deliberately not offered on mobile.

import { useState } from 'react';
import { useNavigate } from 'react-router';
import {
  Alert,
  Box,
  Button,
  Card,
  CardActions,
  CardContent,
  Chip,
  Divider,
  Stack,
  Typography,
} from '@mui/material';
import {
  getDedupCandidates,
  rejectDedupCandidate,
  type Book,
  type DedupCandidate,
} from '../../services/api';
import { mergePairAndWait } from '../../utils/mergeJobOutcome';
import { formatDuration } from '../../utils/mediaFormat';
import { pairReason, runtimeGapNote } from '../../components/review/evidence/pairReason';
import { ConfirmDialog, LoadFrame } from '../components';
import { errorText, useLoad } from '../useLoad';
import { MOBILE_BASE } from '../paths';

const PAGE = 20;

function Side(props: { label: string; id: string; book?: Book | null }) {
  const navigate = useNavigate();
  const { label, id, book } = props;
  return (
    <Box
      role="button"
      tabIndex={0}
      onClick={() => navigate(`${MOBILE_BASE}/book/${encodeURIComponent(id)}`)}
      sx={{ cursor: 'pointer', py: 0.5 }}
    >
      <Typography variant="overline" color="text.secondary">
        {label}
      </Typography>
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

function PairCard(props: {
  c: DedupCandidate;
  onDone: (m: string) => void;
  onError: (m: string) => void;
}) {
  const { c, onDone, onError } = props;
  const [busy, setBusy] = useState(false);
  const [keep, setKeep] = useState<'a' | 'b'>();

  const run = async (fn: () => Promise<void>, msg: string) => {
    setBusy(true);
    try {
      await fn();
      onDone(msg);
    } catch (e) {
      onError(errorText(e));
    } finally {
      setBusy(false);
    }
  };
  const keepId = keep === 'a' ? c.entity_a_id : c.entity_b_id;
  const gap = runtimeGapNote(c.book_a?.duration, c.book_b?.duration);
  const keepTitle = (keep === 'a' ? c.book_a?.title : c.book_b?.title) ?? keepId;

  return (
    <Card variant="outlined">
      <CardContent sx={{ pb: 1 }}>
        <Stack direction="row" spacing={1} sx={{ mb: 1 }}>
          <Chip size="small" label={pairReason(c)} />
          {c.band && <Chip size="small" variant="outlined" label={c.band} />}
          {c.layer !== 'exact' && c.similarity != null && (
            <Chip size="small" variant="outlined" label={`${Math.round(c.similarity * 100)}%`} />
          )}
        </Stack>
        {gap && (
          <Alert severity="warning" sx={{ mb: 1 }}>
            {gap}
          </Alert>
        )}
        <Side label="A" id={c.entity_a_id} book={c.book_a} />
        <Divider sx={{ my: 1 }} />
        <Side label="B" id={c.entity_b_id} book={c.book_b} />
        {c.llm_reason && (
          <Typography variant="body2" color="text.secondary" sx={{ mt: 1 }}>
            {c.llm_reason}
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
          }, 'Linked');
        }}
      />
    </Card>
  );
}

export function MobileDedup() {
  const { data, error, loading, reload } = useLoad((signal) =>
    getDedupCandidates(
      {
        entity_type: 'book',
        status: 'pending',
        include_books: true,
        include_breakdown: true,
        limit: PAGE,
      },
      { signal }
    )
  );
  const [note, setNote] = useState<{ ok: boolean; text: string }>();
  const rows = data?.candidates ?? [];

  return (
    <Stack spacing={1.5}>
      {note && (
        <Alert severity={note.ok ? 'success' : 'error'} onClose={() => setNote(undefined)}>
          {note.text}
        </Alert>
      )}
      {data && (
        <Typography variant="body2" color="text.secondary">
          {data.total} pending{data.total > rows.length ? `, showing ${rows.length}` : ''}
        </Typography>
      )}
      <LoadFrame
        loading={loading}
        error={error}
        empty={rows.length === 0}
        emptyText="No pending pairs."
        onRetry={reload}
      >
        {rows.map((c) => (
          <PairCard
            key={c.id}
            c={c}
            onDone={(text) => {
              setNote({ ok: true, text });
              reload();
            }}
            onError={(text) => setNote({ ok: false, text })}
          />
        ))}
      </LoadFrame>
    </Stack>
  );
}
