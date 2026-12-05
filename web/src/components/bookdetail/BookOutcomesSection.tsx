// file: web/src/components/bookdetail/BookOutcomesSection.tsx
// version: 1.0.0
// guid: 8d3a5f12-6c47-4e90-b2a8-1f7e9c04d635
// last-edited: 2026-11-29
//
// "History / last failures" on the book page: what the pipeline last did for this
// book at each stage (metadata search, apply, tag write, cover embed, read-back
// check, rename) and why anything failed. Data comes from the outcome ledger
// (GET /audiobooks/:id/outcomes). Older entries are never dropped: past the recent
// window they are folded into one archive record per stage, summarised here and
// loaded row by row only on "Show older (N)".
//
// Deep link: /library/:id?tab=history&stage=<stage> (stage is optional and narrows
// the list to one stage).

import { useCallback, useEffect, useState } from 'react';
import { Alert, Box, Button, Chip, CircularProgress, Stack, Typography } from '@mui/material';
import * as api from '../../services/api';

export const OUTCOME_STAGES: readonly api.OutcomeStage[] = [
  'metadata_search',
  'candidate_apply',
  'tag_write',
  'cover_embed',
  'verify_after_write',
  'rename',
];

const STAGE_LABELS: Record<api.OutcomeStage, string> = {
  metadata_search: 'Metadata search',
  candidate_apply: 'Apply a candidate',
  tag_write: 'Write tags',
  cover_embed: 'Embed cover',
  verify_after_write: 'Check tags after write',
  rename: 'Rename files',
};

/** The stage a `?stage=` value names, or null. */
export function parseOutcomeStage(raw: string | null | undefined): api.OutcomeStage | null {
  return (OUTCOME_STAGES as readonly string[]).includes(raw ?? '')
    ? (raw as api.OutcomeStage)
    : null;
}

const when = (iso: string) => {
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString();
};

function Row({ r }: { r: api.BookOutcomeRow }) {
  return (
    <Box sx={{ py: 0.5 }} data-testid="outcome-row">
      <Typography variant="body2">
        <strong>{STAGE_LABELS[r.stage] ?? r.stage}</strong> {r.result}
        {r.reason ? ` (${r.reason})` : ''} · {when(r.at)}
      </Typography>
      {r.detail && (
        <Typography variant="caption" color="text.secondary" sx={{ wordBreak: 'break-word' }}>
          {r.detail}
        </Typography>
      )}
    </Box>
  );
}

export function BookOutcomesSection({
  bookId,
  stage,
  onStageChange,
}: {
  bookId: string;
  stage: api.OutcomeStage | null;
  onStageChange: (s: api.OutcomeStage | null) => void;
}) {
  const [data, setData] = useState<api.BookOutcomes | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [older, setOlder] = useState<Partial<Record<api.OutcomeStage, api.BookOutcomesArchived>>>(
    {}
  );
  const [olderBusy, setOlderBusy] = useState<api.OutcomeStage | null>(null);

  useEffect(() => {
    let live = true;
    setData(null);
    setError(null);
    setOlder({});
    api
      .getBookOutcomes(bookId, stage ?? undefined)
      .then((d) => live && setData(d))
      .catch((e) => live && setError(e instanceof Error ? e.message : 'Failed to load history'));
    return () => {
      live = false;
    };
  }, [bookId, stage]);

  const showOlder = useCallback(
    async (s: api.OutcomeStage) => {
      setOlderBusy(s);
      try {
        const r = await api.getBookOutcomesArchived(bookId, s);
        setOlder((prev) => ({ ...prev, [s]: r }));
      } catch (e) {
        setError(e instanceof Error ? e.message : 'Failed to load older history');
      } finally {
        setOlderBusy(null);
      }
    },
    [bookId]
  );

  if (error) return <Alert severity="error">{error}</Alert>;
  if (!data) return <CircularProgress size={20} aria-label="Loading history" />;

  const stages = stage ? [stage] : OUTCOME_STAGES;
  const failures = data.recent_failures;
  const archived = stages.filter((s) => (data.archive[s]?.count ?? 0) > 0);

  return (
    <Box data-testid="book-outcomes">
      <Stack direction="row" spacing={1} sx={{ flexWrap: 'wrap', mb: 2 }} useFlexGap>
        <Chip
          size="small"
          label="All stages"
          clickable
          variant={stage === null ? 'filled' : 'outlined'}
          onClick={() => onStageChange(null)}
        />
        {OUTCOME_STAGES.map((s) => {
          const l = data.latest[s];
          return (
            <Chip
              key={s}
              size="small"
              clickable
              color={l?.result === 'failed' ? 'error' : 'default'}
              variant={stage === s ? 'filled' : 'outlined'}
              label={`${STAGE_LABELS[s]}${l ? `: ${l.result}` : ''}`}
              onClick={() => onStageChange(stage === s ? null : s)}
            />
          );
        })}
      </Stack>
      <Typography variant="subtitle2" gutterBottom>
        Last failures
      </Typography>
      {failures.length === 0 ? (
        <Typography variant="body2" color="text.secondary">
          No recent failures recorded for this book.
        </Typography>
      ) : (
        failures.map((r, i) => <Row key={`${r.stage}-${r.at}-${i}`} r={r} />)
      )}
      {archived.map((s) => {
        const sum = data.archive[s]!;
        const loaded = older[s];
        return (
          <Box key={s} sx={{ mt: 2 }} data-testid={`outcome-archive-${s}`}>
            <Typography variant="body2" color="text.secondary">
              {STAGE_LABELS[s]}: {sum.count.toLocaleString()} older entries ({when(sum.first)} to{' '}
              {when(sum.last)}).{' '}
              {Object.entries(sum.by_reason ?? {})
                .map(([k, n]) => `${k} ${n}`)
                .join(', ')}
            </Typography>
            {!loaded && (
              <Button size="small" disabled={olderBusy === s} onClick={() => showOlder(s)}>
                Show older ({sum.count.toLocaleString()})
              </Button>
            )}
            {loaded && (
              <>
                {loaded.archived.map((r, i) => (
                  <Row key={`${r.stage}-${r.at}-${i}`} r={r} />
                ))}
                {loaded.truncated && (
                  <Typography variant="caption" color="text.secondary">
                    Showing the newest {loaded.archived.length.toLocaleString()} of{' '}
                    {loaded.archived_total.toLocaleString()}.
                  </Typography>
                )}
              </>
            )}
          </Box>
        );
      })}
    </Box>
  );
}
