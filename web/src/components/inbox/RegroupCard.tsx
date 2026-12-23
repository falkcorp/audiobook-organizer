// file: web/src/components/inbox/RegroupCard.tsx
// guid: 88d574ab-cb92-40f3-84aa-e54e05cccdf7
//
// A held folder group as a card: what the classifier recommends and why, and
// its files with their track number, length and size (a long list folds), so "combine these tracks"
// can be judged here: are these the parts of one book?
//
// Approve sends the chosen action and the row's updated_at, so the server
// refuses (409) if the item changed since it was read. A destructive action
// (combine) is confirmed first.

import { useEffect, useMemo, useState } from 'react';
import {
  Box,
  Button,
  Card,
  CardActions,
  CardContent,
  Chip,
  CircularProgress,
  Stack,
  Typography,
} from '@mui/material';
import { approveReviewItem, rejectReviewItem, type Book, type ReviewItem } from '../../services/api';
import { labelForKind } from '../../lib/reviewKinds';
import {
  actionSpec,
  defaultActionFor,
  evidenceFacts,
  labelForAction,
  memberCount,
  memberEntries,
  parsePayload,
  REVIEW_ACTIONS,
  type MemberEntry,
} from '../../lib/reviewPayload';
import { fetchBooksByIds } from '../../lib/fetchBooksByIds';
import { ConfirmDialog } from '../../mobile/components';
import { errorText } from '../../mobile/useLoad';
import { formatBytes, formatDuration } from '../../utils/mediaFormat';
import { groupNeedsYou } from './needs';
import { NeedsYou } from './NeedsYou';
import { useInboxNav } from './useInboxNav';

/** A longer list than this folds to its first files, so the decision stays within reach. */
const FOLD_OVER = 10;
const FOLD_TO = 6;

const EMPTY = new Map<string, Book>();

const baseName = (p: string) => p.split('/').filter(Boolean).pop() ?? p;

function trackLabel(e: MemberEntry): string | undefined {
  const disc = typeof e.disc === 'number' && e.disc > 0 ? e.disc : undefined;
  const track = typeof e.track === 'number' && e.track > 0 ? e.track : undefined;
  if (!disc && !track) return undefined;
  return `${disc ? `D${disc} ` : ''}#${track ?? '?'}`;
}

/**
 * The files in the group, in the order the hold lists them (the play order a
 * combine writes), each with what we know of it. A member whose book is gone
 * still shows its file name.
 */
function MemberList({ entries }: { entries: MemberEntry[] }) {
  const nav = useInboxNav();
  const ids = useMemo(() => entries.map((e) => e.bookId).filter((id): id is string => !!id), [entries]);
  const [fetched, setBooks] = useState<Map<string, Book>>();
  // Nothing to fetch when the hold names no books: render from the file paths.
  const books = ids.length === 0 ? EMPTY : fetched;
  useEffect(() => {
    if (ids.length === 0) return;
    const ctrl = new AbortController();
    void fetchBooksByIds(ids, ctrl.signal).then((m) => {
      if (!ctrl.signal.aborted) setBooks(m);
    });
    return () => ctrl.abort();
  }, [ids]);

  const known = entries.map((e) => (e.bookId ? books?.get(e.bookId)?.duration : undefined));
  const knownCount = known.filter((d) => d != null && d > 0).length;
  const total = known.reduce<number>((s, d) => s + (d ?? 0), 0);
  const [open, setOpen] = useState(false);
  const foldable = entries.length > FOLD_OVER;
  const listed = foldable && !open ? entries.slice(0, FOLD_TO) : entries;

  return (
    <Box sx={{ mt: 1 }}>
      <Stack direction="row" spacing={1} sx={{ alignItems: 'center', mb: 0.5 }}>
        <Typography variant="overline" color="text.secondary">
          {entries.length} file{entries.length === 1 ? '' : 's'}
        </Typography>
        {books === undefined ? (
          <CircularProgress size={12} aria-label="Loading files" />
        ) : (
          <Typography variant="caption" color="text.secondary">
            {knownCount > 0 ? `total ${formatDuration(total)}` : 'no lengths known'}
            {knownCount > 0 && knownCount < entries.length ? ` (${knownCount} of ${entries.length} known)` : ''}
          </Typography>
        )}
      </Stack>
      <Stack spacing={0.5} component="ol" sx={{ listStyle: 'none', p: 0, m: 0 }}>
        {listed.map((e, i) => {
          const b = e.bookId ? books?.get(e.bookId) : undefined;
          const name = e.filePath ? baseName(e.filePath) : (b?.title ?? e.bookId ?? '(unknown)');
          const label = trackLabel(e);
          const meta = [
            b?.duration ? formatDuration(b.duration) : undefined,
            b?.file_size ? formatBytes(b.file_size) : undefined,
            b?.format?.toUpperCase(),
          ].filter(Boolean);
          const showTitle = b?.title && b.title !== name && !name.startsWith(b.title);
          return (
            <Box
              component="li"
              key={`${e.bookId ?? ''}-${e.filePath}-${i}`}
              role={e.bookId ? 'button' : undefined}
              tabIndex={e.bookId ? 0 : undefined}
              onClick={e.bookId ? () => nav.openBook(e.bookId!) : undefined}
              sx={{
                display: 'flex',
                gap: 1,
                px: 1,
                py: 0.75,
                borderRadius: 1,
                bgcolor: 'action.hover',
                cursor: e.bookId ? 'pointer' : 'default',
                minWidth: 0,
              }}
            >
              <Typography variant="caption" color="primary" sx={{ minWidth: 34, fontWeight: 600, pt: 0.25 }}>
                {label ?? `${i + 1}.`}
              </Typography>
              <Box sx={{ minWidth: 0, flex: 1 }}>
                <Typography variant="body2" sx={{ wordBreak: 'break-word', lineHeight: 1.3 }}>
                  {name}
                </Typography>
                {showTitle && (
                  <Typography variant="caption" color="text.secondary" sx={{ display: 'block', wordBreak: 'break-word' }}>
                    {b?.title}
                  </Typography>
                )}
                {meta.length > 0 && (
                  <Typography variant="caption" color="text.secondary">
                    {meta.join(' · ')}
                  </Typography>
                )}
                {books !== undefined && e.bookId && !b && (
                  <Typography variant="caption" color="warning.main">
                    book no longer exists
                  </Typography>
                )}
              </Box>
            </Box>
          );
        })}
      </Stack>
      {foldable && (
        <Button size="small" sx={{ mt: 0.5 }} aria-expanded={open} onClick={() => setOpen(!open)}>
          {open ? 'Show fewer files' : `Show all ${entries.length.toLocaleString()} files`}
        </Button>
      )}
    </Box>
  );
}

/** One held folder group: every file in it, why it was held, and the decision. */
export function RegroupCard(props: {
  item: ReviewItem;
  onDone: (msg: string) => void;
  onError: (msg: string) => void;
  onSkip: () => void;
}) {
  const { item, onDone, onError, onSkip } = props;
  const payload = useMemo(() => parsePayload(item.payload), [item.payload]);
  const entries = useMemo(() => memberEntries(payload), [payload]);
  const recommended = defaultActionFor(payload);
  const [action, setAction] = useState(item.apply_abandoned_action || recommended);
  const needs = groupNeedsYou(item);
  const spec = actionSpec(action);
  const [busy, setBusy] = useState(false);
  const [confirm, setConfirm] = useState(false);
  const facts = evidenceFacts(payload?.recommendationEvidence);
  const title = payload?.survivorTitle ?? payload?.derived_title ?? payload?.title;
  const folder = payload?.folder ?? item.folder_ref;
  const members = memberCount(payload);

  const run = async (fn: () => Promise<string>) => {
    setBusy(true);
    try {
      onDone(await fn());
    } catch (e) {
      onError(errorText(e));
    } finally {
      setBusy(false);
    }
  };
  const approve = () =>
    run(async () => {
      // The note is the server's account of an approve that succeeded with
      // something to read: nothing ran, or a file was left out.
      const r = await approveReviewItem(item.id, action, item.updated_at);
      return `${labelForAction(action)}: ${r?.note || 'done'}`;
    });
  const reject = () =>
    run(async () => {
      await rejectReviewItem(item.id, item.updated_at);
      return 'Rejected';
    });

  return (
    <Card variant="outlined" data-testid={`regroup-card-${item.id}`}>
      <CardContent sx={{ pb: 1 }}>
        <NeedsYou warn={needs.warn}>{needs.text}</NeedsYou>
        <Stack direction="row" spacing={1} useFlexGap sx={{ mb: 1, flexWrap: 'wrap' }}>
          <Chip size="small" label={labelForKind(item.kind)} />
          {recommended && (
            <Chip size="small" color="primary" variant="outlined" label={`Suggests: ${labelForAction(recommended)}`} />
          )}
          {!recommended && payload?.recommendedAction && (
            <Chip size="small" color="warning" variant="outlined" label={labelForAction(payload.recommendedAction)} />
          )}
        </Stack>
        <Typography variant="body1" sx={{ wordBreak: 'break-word' }}>
          {title || item.summary || item.folder_ref}
        </Typography>
        {folder && folder !== title && (
          <Typography variant="caption" color="text.secondary" sx={{ display: 'block', wordBreak: 'break-all' }}>
            {folder}
          </Typography>
        )}
        {payload?.recommendationReason && (
          <Typography variant="body2" color="text.secondary" sx={{ mt: 0.5 }}>
            {payload.recommendationReason}
          </Typography>
        )}
        {facts.length > 0 && (
          <Stack direction="row" spacing={0.5} useFlexGap sx={{ flexWrap: 'wrap', mt: 0.75 }}>
            {facts.map((f) => (
              <Chip
                key={f.label}
                size="small"
                variant="outlined"
                color={f.warn ? 'warning' : 'default'}
                label={f.label}
              />
            ))}
          </Stack>
        )}
        {entries.length > 0 ? (
          <MemberList entries={entries} />
        ) : (
          members !== undefined && (
            <Typography variant="caption" color="text.secondary" sx={{ display: 'block', mt: 1 }}>
              {members} member{members === 1 ? '' : 's'}; the file list was not recorded on this hold.
            </Typography>
          )
        )}

        <Typography variant="caption" color="text.secondary" sx={{ display: 'block', mt: 1.5 }}>
          Decision
        </Typography>
        <Stack direction="row" spacing={0.5} useFlexGap sx={{ flexWrap: 'wrap', mt: 0.5 }}>
          {REVIEW_ACTIONS.filter((a) => a.approvable).map((a) => (
            <Chip
              key={a.value}
              label={a.label}
              color={action === a.value ? (a.destructive ? 'error' : 'primary') : 'default'}
              variant={action === a.value ? 'filled' : 'outlined'}
              onClick={() => setAction(a.value)}
            />
          ))}
        </Stack>
        {spec?.description && (
          <Typography variant="caption" color="text.secondary" sx={{ display: 'block', mt: 0.5 }}>
            {spec.description}
          </Typography>
        )}
      </CardContent>
      <CardActions>
        <Button
          variant="contained"
          disabled={busy || !spec?.approvable}
          onClick={() => (spec?.destructive ? setConfirm(true) : void approve())}
        >
          {action ? `Approve: ${labelForAction(action)}` : 'Pick a decision'}
        </Button>
        <Button disabled={busy} onClick={() => void reject()}>
          Reject
        </Button>
        <Button disabled={busy} color="inherit" onClick={onSkip}>
          Skip
        </Button>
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
