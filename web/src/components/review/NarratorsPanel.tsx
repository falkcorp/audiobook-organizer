// file: web/src/components/review/NarratorsPanel.tsx
// guid: 01c58b1c-c418-4a67-bb02-3026bf90c7fa

/**
 * The Narrators sub-view of Review → Authors: narrator records that look like
 * one person ("R.C. Bray" / "R. C. Bray"), each group with a keeper and the
 * records to fold into it. Merge starts a books.dedup.narrator-merge run, which
 * shows in Activity and can be undone from there.
 *
 * Self-contained on purpose: the Authors and Series sub-views share the large
 * useAuthorsLane hook; narrators need only a list, two choices per group and one
 * write, so they keep their own small state here.
 */

import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Card,
  CardContent,
  Checkbox,
  Chip,
  CircularProgress,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Radio,
  Stack,
  Tooltip,
  Typography,
} from '@mui/material';
import MergeIcon from '@mui/icons-material/MergeType';
import RefreshIcon from '@mui/icons-material/Refresh';
import * as api from '../../services/api';
import { useToast } from '../toast/ToastProvider';
import { AuthorsSubViewSwitch } from './AuthorsSubViewSwitch';
import type { AuthorsLane } from './lanes/useAuthorsLane';
import {
  fetchNarratorGroups,
  startNarratorMerge,
  type NarratorGroup,
  type NarratorRef,
} from './lanes/narratorsReads';

const POLL_MS = 1500;

interface Choice {
  keepId: number;
  /** Ids left out of the merge. The keeper is never left out. */
  excluded: ReadonlySet<number>;
}

const groupKey = (g: NarratorGroup) => String(g.canonical.id);
const members = (g: NarratorGroup): NarratorRef[] => [g.canonical, ...g.variants];

export function NarratorsPanel({ authors }: { authors: AuthorsLane }) {
  const { toast } = useToast();
  const [groups, setGroups] = useState<NarratorGroup[] | null>(null);
  const [total, setTotal] = useState(0);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [choices, setChoices] = useState<Record<string, Choice>>({});
  const [busy, setBusy] = useState<string | null>(null);
  const [confirmAll, setConfirmAll] = useState(false);
  const life = useRef<AbortController | null>(null);

  const load = useCallback(async (refresh: boolean) => {
    life.current?.abort();
    const ctrl = new AbortController();
    life.current = ctrl;
    setLoading(true);
    setError(null);
    try {
      const res = await fetchNarratorGroups(ctrl.signal, refresh);
      if (ctrl.signal.aborted) return;
      setGroups(res.groups);
      setTotal(res.totalNarrators);
    } catch (e) {
      if (!ctrl.signal.aborted)
        setError(e instanceof Error ? e.message : 'Failed to load duplicate narrators');
    } finally {
      if (!ctrl.signal.aborted) setLoading(false);
    }
  }, []);

  // The first read sets state only when it answers (no synchronous setState in
  // the effect); Rescan goes through load.
  useEffect(() => {
    const ctrl = new AbortController();
    life.current = ctrl;
    fetchNarratorGroups(ctrl.signal)
      .then((res) => {
        if (ctrl.signal.aborted) return;
        setGroups(res.groups);
        setTotal(res.totalNarrators);
      })
      .catch((e: unknown) => {
        if (!ctrl.signal.aborted)
          setError(e instanceof Error ? e.message : 'Failed to load duplicate narrators');
      });
    return () => ctrl.abort();
  }, []);

  const choiceOf = useCallback(
    (g: NarratorGroup): Choice =>
      choices[groupKey(g)] ?? { keepId: g.canonical.id, excluded: new Set() },
    [choices]
  );

  const setChoice = (g: NarratorGroup, next: Choice) =>
    setChoices((c) => ({ ...c, [groupKey(g)]: next }));

  const plan = useCallback(
    (g: NarratorGroup) => {
      const ch = choiceOf(g);
      const mergeIds = members(g)
        .map((m) => m.id)
        .filter((id) => id !== ch.keepId && !ch.excluded.has(id));
      return { keepId: ch.keepId, mergeIds };
    },
    [choiceOf]
  );

  /** Merges one group and waits for the run. Returns whether it finished cleanly. */
  const mergeOne = useCallback(
    async (g: NarratorGroup): Promise<boolean> => {
      const { keepId, mergeIds } = plan(g);
      if (mergeIds.length === 0) return true;
      const keepName = members(g).find((m) => m.id === keepId)?.name ?? '';
      setBusy(groupKey(g));
      try {
        const id = await startNarratorMerge(keepId, mergeIds);
        const final = await api.pollOperationV2(id, undefined, POLL_MS);
        if (final.status !== 'completed') {
          toast(
            `Merge into ${keepName} did not finish cleanly: ${final.error_message || final.status}`,
            'error'
          );
          return false;
        }
        setGroups((gs) => (gs ? gs.filter((x) => groupKey(x) !== groupKey(g)) : gs));
        return true;
      } catch (e) {
        toast(
          `Merge into ${keepName} failed${e instanceof Error && e.message ? `: ${e.message}` : ''}`,
          'error'
        );
        return false;
      } finally {
        setBusy(null);
      }
    },
    [plan, toast]
  );

  const mergeAll = useCallback(async () => {
    setConfirmAll(false);
    const todo = (groups ?? []).filter((g) => g.exact && plan(g).mergeIds.length > 0);
    let ok = 0;
    for (const g of todo) {
      if (await mergeOne(g)) ok++;
    }
    toast(
      `Merged ${ok} of ${todo.length} narrator group(s). Undo is in Activity.`,
      ok === todo.length ? 'success' : 'warning'
    );
    void load(true);
  }, [groups, load, mergeOne, plan, toast]);

  const shown = useMemo(() => groups ?? [], [groups]);
  const mergeableCount = useMemo(
    () => shown.filter((g) => g.exact && plan(g).mergeIds.length > 0).length,
    [shown, plan]
  );

  return (
    <Box
      sx={{ flex: 1, minHeight: 0, display: 'flex', flexDirection: 'column' }}
      data-testid="narrators-panel"
    >
      <Box sx={{ borderBottom: 1, borderColor: 'divider', px: 2, py: 1 }}>
        <Stack
          direction="row"
          spacing={1}
          useFlexGap
          sx={{ flexWrap: 'wrap', alignItems: 'center' }}
        >
          <AuthorsSubViewSwitch view={authors.view} onChange={authors.setView} />
          <Typography variant="body2" sx={{ color: 'text.secondary', flexGrow: 1 }}>
            Narrator records that look like one person. Pick the name to keep; the others are folded
            into it on every book. Undo from Activity.
          </Typography>
          <Button
            startIcon={<RefreshIcon />}
            onClick={() => void load(true)}
            disabled={loading || busy !== null}
          >
            Rescan
          </Button>
          {mergeableCount > 0 && (
            <Button
              variant="contained"
              color="warning"
              startIcon={<MergeIcon />}
              onClick={() => setConfirmAll(true)}
              disabled={busy !== null}
              data-testid="narrators-merge-all"
            >
              Merge all ({mergeableCount})
            </Button>
          )}
        </Stack>
      </Box>
      <Box sx={{ flex: 1, minHeight: 0, overflow: 'auto', p: 2 }}>
        {error && <Alert severity="error">Could not load duplicate narrators: {error}</Alert>}
        {(loading || !error) && groups === null && <CircularProgress size={24} />}
        {!error && groups !== null && shown.length === 0 && (
          <Typography data-testid="narrators-empty">
            No duplicate narrators among {total.toLocaleString()} narrators.
          </Typography>
        )}
        {shown.length > 0 && (
          <Typography variant="body2" sx={{ color: 'text.secondary', mb: 1 }}>
            {shown.length} group(s) among {total.toLocaleString()} narrators
          </Typography>
        )}
        <Stack spacing={1}>
          {shown.map((g) => {
            const ch = choiceOf(g);
            const { mergeIds } = plan(g);
            const key = groupKey(g);
            return (
              <Card key={key} variant="outlined" data-testid={`narrator-group-${key}`}>
                <CardContent sx={{ py: 1, '&:last-child': { pb: 1 } }}>
                  <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
                    <Typography variant="subtitle1" sx={{ flexGrow: 1 }}>
                      {members(g).find((m) => m.id === ch.keepId)?.name}
                    </Typography>
                    {g.exact ? (
                      <Chip size="small" color="success" label="Same spelling" />
                    ) : (
                      <Chip size="small" color="warning" label="Similar name: check" />
                    )}
                    <Chip size="small" label={`${g.book_count} book(s)`} />
                    <Button
                      size="small"
                      variant="contained"
                      startIcon={busy === key ? <CircularProgress size={14} /> : <MergeIcon />}
                      disabled={busy !== null || mergeIds.length === 0}
                      onClick={() =>
                        void mergeOne(g).then(
                          (ok) => ok && toast('Narrators merged. Undo is in Activity.', 'success')
                        )
                      }
                      data-testid={`narrator-merge-${key}`}
                    >
                      Merge {mergeIds.length}
                    </Button>
                  </Stack>
                  {members(g).map((m) => {
                    const isKeep = m.id === ch.keepId;
                    return (
                      <Stack key={m.id} direction="row" spacing={1} sx={{ alignItems: 'center' }}>
                        <Tooltip title="Keep this name">
                          <Radio
                            size="small"
                            checked={isKeep}
                            onChange={() => {
                              const excluded = new Set(ch.excluded);
                              excluded.delete(m.id);
                              setChoice(g, { keepId: m.id, excluded });
                            }}
                            slotProps={{ input: { 'aria-label': `Keep ${m.name}` } }}
                          />
                        </Tooltip>
                        <Tooltip title={isKeep ? 'The name kept' : 'Include in the merge'}>
                          <span>
                            <Checkbox
                              size="small"
                              disabled={isKeep}
                              checked={isKeep || !ch.excluded.has(m.id)}
                              onChange={(e) => {
                                const excluded = new Set(ch.excluded);
                                if (e.target.checked) excluded.delete(m.id);
                                else excluded.add(m.id);
                                setChoice(g, { ...ch, excluded });
                              }}
                              slotProps={{ input: { 'aria-label': `Merge ${m.name}` } }}
                            />
                          </span>
                        </Tooltip>
                        <Typography variant="body2" sx={{ flexGrow: 1 }}>
                          {m.name}
                        </Typography>
                        <Typography variant="body2" sx={{ color: 'text.secondary' }}>
                          {m.book_count} book(s) · #{m.id}
                        </Typography>
                      </Stack>
                    );
                  })}
                </CardContent>
              </Card>
            );
          })}
        </Stack>
      </Box>
      <Dialog open={confirmAll} onClose={() => setConfirmAll(false)}>
        <DialogTitle>Merge all {mergeableCount} same-spelling groups?</DialogTitle>
        <DialogContent>
          <Typography>
            Only groups whose names differ just in spacing, case, accents or punctuation are
            included. Similar-name groups need their own Merge button. Each group is merged into the name selected in it, one after another. Every merge can be
            undone from Activity.
          </Typography>
        </DialogContent>
        <DialogActions>
          <Button onClick={() => setConfirmAll(false)}>Cancel</Button>
          <Button
            variant="contained"
            color="warning"
            onClick={() => void mergeAll()}
            data-testid="narrators-merge-all-confirm"
          >
            Merge all
          </Button>
        </DialogActions>
      </Dialog>
    </Box>
  );
}
