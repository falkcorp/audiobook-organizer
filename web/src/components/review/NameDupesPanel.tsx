// file: web/src/components/review/NameDupesPanel.tsx
// guid: be576d39-c6db-44db-9b01-9bcdb33da456

/**
 * The shared body of the Narrators and Publishers sub-views of Review → Authors:
 * records that look like one name ("R.C. Bray" / "R. C. Bray"), each group with a
 * keeper and the records to fold into it. Merge starts one run per group, which
 * shows in Activity and can be undone from there.
 *
 * Self-contained on purpose: the Authors and Series sub-views share the large
 * useAuthorsLane hook; these need only a list, a few choices per group and one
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
  TextField,
  Tooltip,
  Typography,
} from '@mui/material';
import MergeIcon from '@mui/icons-material/MergeType';
import RefreshIcon from '@mui/icons-material/Refresh';
import * as api from '../../services/api';
import { useToast } from '../toast/ToastProvider';
import { AuthorsSubViewSwitch } from './AuthorsSubViewSwitch';
import type { AuthorsLane } from './lanes/useAuthorsLane';

const POLL_MS = 1500;

export interface NameRef {
  id: number;
  name: string;
  book_count: number;
  /** The texts books carry for this record, where that can differ from its name. */
  written?: { text: string; book_count: number }[];
}

export interface NameGroup {
  canonical: NameRef;
  variants: NameRef[];
  book_count: number;
  /** The names differ only in ways that cannot mean two; false = needs a look. */
  exact?: boolean;
}

export interface NameDupesConfig {
  /** Lower-case singular; also the test id prefix. */
  noun: 'narrator' | 'publisher';
  intro: string;
  /** What an exact group's names differ in, for the Merge all dialog. */
  exactMeans: string;
  /** The kept name can be typed, not only picked. */
  editableName?: boolean;
  fetchGroups: (
    signal: AbortSignal,
    refresh?: boolean
  ) => Promise<{ groups: NameGroup[]; total: number }>;
  startMerge: (keepId: number, mergeIds: number[], name: string) => Promise<string>;
}

interface Choice {
  keepId: number;
  /** A typed name; unset keeps the kept record's own. */
  name?: string;
  /** Ids left out of the merge. The keeper is never left out. */
  excluded: ReadonlySet<number>;
}

const groupKey = (g: NameGroup) => String(g.canonical.id);
const members = (g: NameGroup): NameRef[] => [g.canonical, ...g.variants];

/** The spellings of a record that are not its name. */
const otherSpellings = (m: NameRef) => (m.written ?? []).filter((w) => w.text !== m.name);

export function NameDupesPanel({
  authors,
  config,
}: {
  authors: AuthorsLane;
  config: NameDupesConfig;
}) {
  const { noun, fetchGroups, startMerge } = config;
  const nouns = `${noun}s`;
  const Noun = noun[0].toUpperCase() + noun.slice(1);
  const { toast } = useToast();
  const [groups, setGroups] = useState<NameGroup[] | null>(null);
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
      const res = await fetchGroups(ctrl.signal, refresh);
      if (ctrl.signal.aborted) return;
      setGroups(res.groups);
      setTotal(res.total);
    } catch (e) {
      if (!ctrl.signal.aborted)
        setError(e instanceof Error ? e.message : `Failed to load duplicate ${nouns}`);
    } finally {
      if (!ctrl.signal.aborted) setLoading(false);
    }
  }, [fetchGroups, nouns]);

  // The first read sets state only when it answers (no synchronous setState in
  // the effect); Rescan goes through load.
  useEffect(() => {
    const ctrl = new AbortController();
    life.current = ctrl;
    fetchGroups(ctrl.signal)
      .then((res) => {
        if (ctrl.signal.aborted) return;
        setGroups(res.groups);
        setTotal(res.total);
      })
      .catch((e: unknown) => {
        if (!ctrl.signal.aborted)
          setError(e instanceof Error ? e.message : `Failed to load duplicate ${nouns}`);
      });
    return () => ctrl.abort();
  }, [fetchGroups, nouns]);

  const choiceOf = useCallback(
    (g: NameGroup): Choice =>
      choices[groupKey(g)] ?? { keepId: g.canonical.id, excluded: new Set() },
    [choices]
  );

  const setChoice = (g: NameGroup, next: Choice) =>
    setChoices((c) => ({ ...c, [groupKey(g)]: next }));

  const plan = useCallback(
    (g: NameGroup) => {
      const ch = choiceOf(g);
      const mergeIds = members(g)
        .map((m) => m.id)
        .filter((id) => id !== ch.keepId && !ch.excluded.has(id));
      const kept = members(g).find((m) => m.id === ch.keepId) ?? g.canonical;
      const name = ch.name?.trim() || kept.name;
      // With nothing to fold in, a merge still writes the name on the books that
      // spell it another way.
      const respells = name !== kept.name || (kept.written ?? []).some((w) => w.text !== name);
      return { keepId: ch.keepId, mergeIds, name, hasWork: mergeIds.length > 0 || respells };
    },
    [choiceOf]
  );

  /** Merges one group and waits for the run. Returns whether it finished cleanly. */
  const mergeOne = useCallback(
    async (g: NameGroup): Promise<boolean> => {
      const { keepId, mergeIds, name: keepName, hasWork } = plan(g);
      if (!hasWork) return true;
      setBusy(groupKey(g));
      try {
        const id = await startMerge(keepId, mergeIds, keepName);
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
    [plan, startMerge, toast]
  );

  const mergeAll = useCallback(async () => {
    setConfirmAll(false);
    const todo = (groups ?? []).filter((g) => g.exact && plan(g).hasWork);
    let ok = 0;
    for (const g of todo) {
      if (await mergeOne(g)) ok++;
    }
    toast(
      `Merged ${ok} of ${todo.length} ${noun} group(s). Undo is in Activity.`,
      ok === todo.length ? 'success' : 'warning'
    );
    void load(true);
  }, [groups, load, mergeOne, noun, plan, toast]);

  const shown = useMemo(() => groups ?? [], [groups]);
  const mergeableCount = useMemo(
    () => shown.filter((g) => g.exact && plan(g).hasWork).length,
    [shown, plan]
  );

  return (
    <Box
      sx={{ flex: 1, minHeight: 0, display: 'flex', flexDirection: 'column' }}
      data-testid={`${nouns}-panel`}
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
            {config.intro}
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
              data-testid={`${nouns}-merge-all`}
            >
              Merge all ({mergeableCount})
            </Button>
          )}
        </Stack>
      </Box>
      <Box sx={{ flex: 1, minHeight: 0, overflow: 'auto', p: 2 }}>
        {error && <Alert severity="error">Could not load duplicate {nouns}: {error}</Alert>}
        {(loading || !error) && groups === null && <CircularProgress size={24} />}
        {!error && groups !== null && shown.length === 0 && (
          <Typography data-testid={`${nouns}-empty`}>
            No duplicate {nouns} among {total.toLocaleString()} {nouns}.
          </Typography>
        )}
        {shown.length > 0 && (
          <Typography variant="body2" sx={{ color: 'text.secondary', mb: 1 }}>
            {shown.length} group(s) among {total.toLocaleString()} {nouns}
          </Typography>
        )}
        <Stack spacing={1}>
          {shown.map((g) => {
            const ch = choiceOf(g);
            const { mergeIds, name, hasWork } = plan(g);
            const key = groupKey(g);
            return (
              <Card key={key} variant="outlined" data-testid={`${noun}-group-${key}`}>
                <CardContent sx={{ py: 1, '&:last-child': { pb: 1 } }}>
                  <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
                    <Typography variant="subtitle1" sx={{ flexGrow: 1 }}>
                      {name}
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
                      disabled={busy !== null || !hasWork}
                      onClick={() =>
                        void mergeOne(g).then(
                          (ok) => ok && toast(`${Noun}s merged. Undo is in Activity.`, 'success')
                        )
                      }
                      data-testid={`${noun}-merge-${key}`}
                    >
                      {mergeIds.length > 0 ? `Merge ${mergeIds.length}` : 'Fix spelling'}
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
                              setChoice(g, { ...ch, keepId: m.id, excluded });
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
                          {otherSpellings(m).length > 0 && (
                            <Typography
                              component="span"
                              variant="body2"
                              sx={{ color: 'text.secondary' }}
                            >
                              {` also written ${otherSpellings(m)
                                .map((w) => `${w.text} (${w.book_count})`)
                                .join(', ')}`}
                            </Typography>
                          )}
                        </Typography>
                        <Typography variant="body2" sx={{ color: 'text.secondary' }}>
                          {m.book_count} book(s) · #{m.id}
                        </Typography>
                      </Stack>
                    );
                  })}
                  {config.editableName && (
                    <TextField
                      size="small"
                      label="Name to write on every book"
                      value={ch.name ?? name}
                      onChange={(e) => setChoice(g, { ...ch, name: e.target.value })}
                      disabled={busy !== null}
                      sx={{ mt: 1, minWidth: 280 }}
                      slotProps={{ htmlInput: { 'data-testid': `${noun}-name-${key}` } }}
                    />
                  )}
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
            Only groups whose names differ just in {config.exactMeans} are included. Similar-name
            groups need their own Merge button. Each group is merged into the name selected in it,
            one after another. Every merge can be undone from Activity.
          </Typography>
        </DialogContent>
        <DialogActions>
          <Button onClick={() => setConfirmAll(false)}>Cancel</Button>
          <Button
            variant="contained"
            color="warning"
            onClick={() => void mergeAll()}
            data-testid={`${nouns}-merge-all-confirm`}
          >
            Merge all
          </Button>
        </DialogActions>
      </Dialog>
    </Box>
  );
}
