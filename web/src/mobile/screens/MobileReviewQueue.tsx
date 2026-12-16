// file: web/src/mobile/screens/MobileReviewQueue.tsx
// guid: 4fc5ac9f-392f-4f63-b6a9-e87e412018d6
//
// The review queue as a stack of cards: what the classifier recommends, and
// Approve / Reject. Approve sends the payload's default action and the row's
// updated_at, so the server refuses (409) if the item changed since it was
// read rather than applying a decision made against stale state. A destructive
// default (e.g. "combine") is confirmed first. Bulk actions stay desktop-only.

import { useState } from 'react';
import { useNavigate } from 'react-router';
import { Alert, Button, Card, CardActions, CardContent, Chip, Stack, Typography } from '@mui/material';
import { approveReviewItem, getReviewItems, rejectReviewItem, type ReviewItem } from '../../services/api';
import { labelForKind } from '../../lib/reviewKinds';
import { actionSpec, defaultActionFor, labelForAction, memberIDs, parsePayload } from '../../lib/reviewPayload';
import { ConfirmDialog, LoadFrame } from '../components';
import { errorText, useLoad } from '../useLoad';
import { MOBILE_BASE } from '../paths';

const PAGE = 25;

function ReviewCard(props: { item: ReviewItem; onDone: (msg: string) => void; onError: (msg: string) => void }) {
  const { item, onDone, onError } = props;
  const navigate = useNavigate();
  const payload = parsePayload(item.payload);
  const action = defaultActionFor(payload);
  const spec = actionSpec(action);
  const firstBook = memberIDs(payload)[0];
  const [busy, setBusy] = useState(false);
  const [confirm, setConfirm] = useState(false);

  const run = async (fn: () => Promise<unknown>, msg: string) => {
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
  const approve = () => run(() => approveReviewItem(item.id, action, item.updated_at), 'Approved');
  const reject = () => run(() => rejectReviewItem(item.id, item.updated_at), 'Rejected');

  return (
    <Card variant="outlined">
      <CardContent sx={{ pb: 1 }}>
        <Stack direction="row" spacing={1} sx={{ mb: 1 }}>
          <Chip size="small" label={labelForKind(item.kind)} />
          {action && <Chip size="small" color="primary" variant="outlined" label={labelForAction(action)} />}
        </Stack>
        <Typography variant="body1">{item.summary || item.folder_ref}</Typography>
        {spec?.description && (
          <Typography variant="body2" color="text.secondary" sx={{ mt: 0.5 }}>
            {spec.description}
          </Typography>
        )}
      </CardContent>
      <CardActions>
        <Button
          variant="contained"
          disabled={busy || spec?.approvable === false}
          onClick={() => (spec?.destructive ? setConfirm(true) : void approve())}
        >
          Approve
        </Button>
        <Button disabled={busy} onClick={() => void reject()}>
          Reject
        </Button>
        {firstBook && (
          <Button sx={{ ml: 'auto' }} onClick={() => navigate(`${MOBILE_BASE}/book/${encodeURIComponent(firstBook)}`)}>
            Book
          </Button>
        )}
      </CardActions>
      <ConfirmDialog
        open={confirm}
        title={`${labelForAction(action)}?`}
        body={`${spec?.description ?? ''} This cannot be undone from here.`}
        confirmLabel={labelForAction(action)}
        onClose={() => setConfirm(false)}
        onConfirm={() => {
          setConfirm(false);
          void approve();
        }}
      />
    </Card>
  );
}

export function MobileReviewQueue() {
  const { data, error, loading, reload } = useLoad((signal) => getReviewItems({ limit: PAGE }, { signal }));
  const [note, setNote] = useState<{ ok: boolean; text: string }>();
  const items = data?.items ?? [];

  return (
    <Stack spacing={1.5}>
      {note && (
        <Alert severity={note.ok ? 'success' : 'error'} onClose={() => setNote(undefined)}>
          {note.text}
        </Alert>
      )}
      {data && (
        <Typography variant="body2" color="text.secondary">
          {data.total} pending{data.total > items.length ? `, showing ${items.length}` : ''}
        </Typography>
      )}
      <LoadFrame loading={loading} error={error} empty={items.length === 0} emptyText="Queue is clear." onRetry={reload}>
        {items.map((item) => (
          <ReviewCard
            key={item.id}
            item={item}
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
