// file: web/src/mobile/screens/MobileReviewQueue.tsx
// guid: 4fc5ac9f-392f-4f63-b6a9-e87e412018d6
//
// The review queue as a stack of cards. Each card shows what the classifier
// recommends and why, and every file in the group with its track number,
// length and size, so "combine these tracks" can be judged on the phone: are
// these the parts of one book? Tapping a file opens that book's page.
//
// The reviewer picks the action (the recommendation is preselected when it is
// approvable; an "insufficient evidence" hold has none, so the reviewer must
// choose). Approve sends that action and the row's updated_at, so the server
// refuses (409) if the item changed since it was read rather than applying a
// decision made against stale state. A destructive action (combine) is
// confirmed first. Bulk actions stay desktop-only.
//
// The filters (kind and a text search) are the desktop Regroup lane's, in a
// collapsed panel above the list.

import { useEffect, useMemo, useState } from 'react';
import { useNavigate } from 'react-router';
import {
  Alert,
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
import {
  approveReviewItem,
  getReviewCount,
  getReviewItems,
  rejectReviewItem,
  type Book,
  type ReviewItem,
} from '../../services/api';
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
import { formatBytes, formatDuration } from '../../utils/mediaFormat';
import { ConfirmDialog, LoadFrame } from '../components';
import { ChipChoice, FilterPanel, SearchBox } from '../FilterPanel';
import { activeCount, REVIEW_DEFAULTS, usePersistedFilters } from '../filters';
import { errorText, useLoad } from '../useLoad';
import { MOBILE_BASE } from '../paths';

const PAGE = 25;

const EMPTY = new Map<string, Book>();

const baseName = (p: string) => p.split('/').filter(Boolean).pop() ?? p;

function trackLabel(e: MemberEntry): string | undefined {
  const disc = typeof e.disc === 'number' && e.disc > 0 ? e.disc : undefined;
  const track = typeof e.track === 'number' && e.track > 0 ? e.track : undefined;
  if (!disc && !track) return undefined;
  return `${disc ? `D${disc} ` : ''}#${track ?? '?'}`;
}

/**
 * Every file in the group, in the order the hold lists them (the play order a
 * combine writes), each with what we know of it. A member whose book is gone
 * still shows its file name.
 */
function MemberList({ entries }: { entries: MemberEntry[] }) {
  const navigate = useNavigate();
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
        {entries.map((e, i) => {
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
              onClick={e.bookId ? () => navigate(`${MOBILE_BASE}/book/${encodeURIComponent(e.bookId!)}`) : undefined}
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
    </Box>
  );
}

function ReviewCard(props: {
  item: ReviewItem;
  onDone: (msg: string) => void;
  onError: (msg: string) => void;
  onSkip: () => void;
}) {
  const { item, onDone, onError, onSkip } = props;
  const payload = useMemo(() => parsePayload(item.payload), [item.payload]);
  const entries = useMemo(() => memberEntries(payload), [payload]);
  const recommended = defaultActionFor(payload);
  const [action, setAction] = useState(recommended);
  const spec = actionSpec(action);
  const [busy, setBusy] = useState(false);
  const [confirm, setConfirm] = useState(false);
  const facts = evidenceFacts(payload?.recommendationEvidence);
  const title = payload?.survivorTitle ?? payload?.derived_title ?? payload?.title;
  const folder = payload?.folder ?? item.folder_ref;
  const members = memberCount(payload);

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
  const approve = () => run(() => approveReviewItem(item.id, action, item.updated_at), `${labelForAction(action)}: done`);
  const reject = () => run(() => rejectReviewItem(item.id, item.updated_at), 'Rejected');

  return (
    <Card variant="outlined">
      <CardContent sx={{ pb: 1 }}>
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
          {REVIEW_ACTIONS.filter((a) => a.approvable && !a.unimplemented).map((a) => (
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

export function MobileReviewQueue() {
  const [filters, setFilters, resetFilters] = usePersistedFilters('review', REVIEW_DEFAULTS);
  // Holds skipped for this visit: hidden, and the page asks for that many more
  // so a full page of undecided holds still shows.
  const [skipped, setSkipped] = useState<string[]>([]);
  const { data, error, loading, reload } = useLoad(
    (signal) =>
      getReviewItems(
        { limit: PAGE + skipped.length, kind: filters.kind || undefined, search: filters.q },
        { signal }
      ),
    [filters.kind, filters.q, skipped.length]
  );
  // The kind chips and their counts come from the all-kinds count, not from
  // the list: a kind-filtered list's total is that kind's alone.
  const counts = useLoad(() => getReviewCount());
  const [note, setNote] = useState<{ ok: boolean; text: string }>();
  const items = (data?.items ?? []).filter((it) => !skipped.includes(it.id));
  const kinds = Object.entries(counts.data?.by_kind ?? {})
    .filter(([k, n]) => n > 0 || k === filters.kind)
    .sort((a, b) => b[1] - a[1]);

  return (
    <Stack spacing={1.5}>
      <FilterPanel active={activeCount(filters, REVIEW_DEFAULTS)} onReset={resetFilters}>
        <ChipChoice
          label="Kind"
          value={filters.kind}
          options={kinds.map(([k, n]) => ({ value: k, label: `${labelForKind(k)} (${n.toLocaleString()})` }))}
          onChange={(kind) => setFilters({ kind })}
        />
        <SearchBox
          label="Search folders and files"
          value={filters.q}
          onChange={(q) => setFilters({ q })}
        />
      </FilterPanel>
      {note && (
        <Alert severity={note.ok ? 'success' : 'error'} onClose={() => setNote(undefined)}>
          {note.text}
        </Alert>
      )}
      {data && (
        <Typography variant="body2" color="text.secondary">
          {data.total.toLocaleString()} pending{activeCount(filters, REVIEW_DEFAULTS) ? ' matching' : ''}
          {data.total > items.length ? `, showing ${items.length}` : ''}
          {skipped.length > 0 && (
            <>
              {' · '}
              <Box
                component="span"
                role="button"
                tabIndex={0}
                sx={{ cursor: 'pointer', textDecoration: 'underline' }}
                onClick={() => setSkipped([])}
              >
                {skipped.length} skipped, show again
              </Box>
            </>
          )}
        </Typography>
      )}
      <LoadFrame
        loading={loading}
        error={error}
        empty={items.length === 0}
        emptyText={activeCount(filters, REVIEW_DEFAULTS) ? 'Nothing matches these filters.' : 'Queue is clear.'}
        onRetry={reload}
      >
        {items.map((item) => (
          <ReviewCard
            key={`${item.id}-${item.updated_at}`}
            item={item}
            onDone={(text) => {
              setNote({ ok: true, text });
              reload();
              counts.reload();
            }}
            onError={(text) => setNote({ ok: false, text })}
            onSkip={() => setSkipped((s) => [...s, item.id])}
          />
        ))}
      </LoadFrame>
    </Stack>
  );
}
