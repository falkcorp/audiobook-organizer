// file: web/src/modules/books/pages/FixLibraryCard.tsx
// guid: 3a71c087-0748-4424-9df1-338e3533de11

// A books system widget (placement "system"): the grouped fix operations
// (books.fix.<group>, internal/fixgroups). Each group has Check (a preview run of
// every member) and Fix (a live run of the default members, in order), and an
// Advanced list to tick members. Repairs-lane fixers only plan inside a group, so
// a finished run offers one action that applies every low-risk row of those plans.
// Design: docs/plans/2026-12-21-grouped-fix-operations.md.

import { useCallback, useEffect, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Card,
  CardContent,
  CardHeader,
  Checkbox,
  Chip,
  CircularProgress,
  Collapse,
  Dialog,
  DialogActions,
  DialogContent,
  DialogContentText,
  DialogTitle,
  FormControlLabel,
  Link,
  Stack,
  Typography,
} from '@mui/material';
import { isTerminalRunState } from '@mediacore/shell';
import * as api from '../../../services/api';
import * as coreTasks from '../../../services/coreTasks';
import { pagePaths, withQuery } from '../../../lib/pagePaths';

const REPAIRS_PREFIX = 'books.repairs.';
const POLL_MS = 3000;

/** The members a default Fix run starts: not off, not needing input, not held. */
export function defaultFixMembers(g: api.FixGroup): string[] {
  return g.members.filter((m) => !m.fix_off && !m.needs_input && !m.held).map((m) => m.kind);
}

/** The members a person can tick at all. */
function startable(m: api.FixGroupMember): boolean {
  return !m.needs_input && !m.held;
}

const stateLabel: Record<string, string> = {
  succeeded: 'done',
  planned: 'plan ready to review',
  failed: 'failed',
  canceled: 'canceled',
  no_preview: 'no preview (runs only in Fix)',
  not_started: 'not started',
};

const stateColor: Record<string, 'success' | 'info' | 'error' | 'default' | 'warning'> = {
  succeeded: 'success',
  planned: 'info',
  failed: 'error',
  not_started: 'error',
  canceled: 'warning',
  no_preview: 'default',
};

interface GroupRun {
  id: string;
  mode: 'check' | 'fix';
  state: string;
  result?: api.FixGroupResult;
  error?: string;
}

/** Every applicable low-risk row id of one fixer plan. */
async function lowRiskRows(fixerId: string, planId: string): Promise<string[]> {
  const ids: string[] = [];
  for (let offset = 0; ; offset += api.REPAIRS_ROWS_MAX_LIMIT) {
    const page = await api.getRepairPlanRows(fixerId, planId, {
      filter: 'applicable',
      offset,
      limit: api.REPAIRS_ROWS_MAX_LIMIT,
    });
    for (const r of page.rows) if (r.risk === 'low') ids.push(r.row_id);
    if (page.rows.length < api.REPAIRS_ROWS_MAX_LIMIT) return ids;
  }
}

function GroupRow({ group, titles }: { group: api.FixGroup; titles: Record<string, string> }) {
  const [chosen, setChosen] = useState<Set<string>>(() => new Set(defaultFixMembers(group)));
  const [advanced, setAdvanced] = useState(false);
  const [confirmFix, setConfirmFix] = useState(false);
  const [run, setRun] = useState<GroupRun | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [applying, setApplying] = useState(false);
  const [applied, setApplied] = useState<string | null>(null);
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(
    () => () => {
      if (timer.current) clearTimeout(timer.current);
    },
    []
  );

  const isDefault =
    chosen.size === defaultFixMembers(group).length &&
    defaultFixMembers(group).every((k) => chosen.has(k));

  const poll = useCallback((id: string, mode: 'check' | 'fix') => {
    const tick = async () => {
      try {
        const r = await coreTasks.getRun(id);
        if (!isTerminalRunState(r.state)) {
          setRun({ id, mode, state: r.state });
          timer.current = setTimeout(() => void tick(), POLL_MS);
          return;
        }
        let result: api.FixGroupResult | undefined;
        try {
          result = (await api.getOperationResult(id)).result_data as api.FixGroupResult;
        } catch {
          result = undefined;
        }
        setRun({ id, mode, state: r.state, result, error: r.error || r.reason });
      } catch (e) {
        setError(e instanceof Error ? e.message : 'Failed to follow the run');
      }
    };
    void tick();
  }, []);

  const start = async (mode: 'check' | 'fix') => {
    setConfirmFix(false);
    setError(null);
    setApplied(null);
    try {
      // Check previews every member by default; Fix runs the ticked ones. A
      // ticked set equal to the defaults is sent as no set, so the server's
      // defaults apply.
      const params = mode === 'fix' && !isDefault ? { members: [...chosen] } : undefined;
      const started = await coreTasks.startKind(group.kind, {
        mode: mode === 'check' ? 'preview' : 'live',
        params,
      });
      setRun({ id: started.id, mode, state: 'queued' });
      if (started.id) poll(started.id, mode);
    } catch (e) {
      setError(e instanceof Error ? e.message : `Failed to start ${group.title}`);
    }
  };

  const plans = (run?.result?.members ?? []).filter(
    (m) => m.state === 'planned' && m.run_id && m.kind.startsWith(REPAIRS_PREFIX)
  );

  const applyLowRisk = async () => {
    setApplying(true);
    setError(null);
    let rows = 0;
    let fixers = 0;
    try {
      for (const p of plans) {
        const fixerId = p.kind.slice(REPAIRS_PREFIX.length);
        const ids = await lowRiskRows(fixerId, p.run_id as string);
        if (ids.length === 0) continue;
        await api.startRepairApply(fixerId, p.run_id as string, ids);
        rows += ids.length;
        fixers++;
      }
      setApplied(
        rows === 0
          ? 'No low-risk rows to apply. Rows marked for review wait in the Repairs tab.'
          : `Applying ${rows} low-risk row(s) from ${fixers} fixer(s). Rows marked for review wait in the Repairs tab.`
      );
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Failed to apply the fixer plans');
    } finally {
      setApplying(false);
    }
  };

  const running = run !== null && !isTerminalRunState(run.state);
  const title = (k: string) => titles[k] || k;

  return (
    <Box
      data-testid={`fix-group-${group.id}`}
      sx={{ py: 1.5, borderBottom: 1, borderColor: 'divider' }}
    >
      <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, flexWrap: 'wrap' }}>
        <Box sx={{ flex: 1, minWidth: 220 }}>
          <Typography variant="subtitle2">{group.title}</Typography>
          <Typography variant="caption" sx={{ color: 'text.secondary', display: 'block' }}>
            {group.summary}
          </Typography>
        </Box>
        <Button
          size="small"
          variant="outlined"
          disabled={running}
          onClick={() => void start('check')}
        >
          Check
        </Button>
        <Button
          size="small"
          variant="contained"
          disabled={running || chosen.size === 0}
          onClick={() => setConfirmFix(true)}
        >
          Fix
        </Button>
        <Button size="small" onClick={() => setAdvanced((a) => !a)}>
          {advanced ? 'Hide steps' : `Advanced (${chosen.size}/${group.members.length})`}
        </Button>
      </Box>

      <Collapse in={advanced} unmountOnExit>
        <Stack sx={{ pl: 1, pt: 1 }}>
          {group.members.map((m) => (
            <Box key={m.kind}>
              <FormControlLabel
                control={
                  <Checkbox
                    size="small"
                    checked={chosen.has(m.kind)}
                    disabled={!startable(m)}
                    onChange={(e) =>
                      setChosen((prev) => {
                        const next = new Set(prev);
                        if (e.target.checked) next.add(m.kind);
                        else next.delete(m.kind);
                        return next;
                      })
                    }
                  />
                }
                label={
                  <Typography variant="body2">
                    {title(m.kind)}
                    {m.check_only && <Chip size="small" label="report" sx={{ ml: 1 }} />}
                    {m.kind.startsWith(REPAIRS_PREFIX) && (
                      <Chip size="small" label="plan to review" sx={{ ml: 1 }} />
                    )}
                  </Typography>
                }
              />
              {(m.fix_off || m.needs_input || m.held) && (
                <Typography
                  variant="caption"
                  sx={{ color: 'text.secondary', display: 'block', ml: 4, mt: -0.5 }}
                >
                  {m.held || m.needs_input || m.fix_off}
                </Typography>
              )}
            </Box>
          ))}
        </Stack>
      </Collapse>

      {error && (
        <Alert severity="error" sx={{ mt: 1 }} onClose={() => setError(null)}>
          {error}
        </Alert>
      )}

      {run && (
        <Box sx={{ mt: 1 }} data-testid={`fix-group-run-${group.id}`}>
          <Typography variant="caption" sx={{ color: 'text.secondary' }}>
            {run.mode === 'check' ? 'Check' : 'Fix'} run {run.id}:{' '}
            {running ? `${run.state}…` : run.state}
            {running && <CircularProgress size={12} sx={{ ml: 1 }} />}
          </Typography>
          {run.error && !running && run.state !== 'succeeded' && (
            <Typography variant="caption" sx={{ color: 'error.main', display: 'block' }}>
              {run.error}
            </Typography>
          )}
          {run.result && (
            <Stack spacing={0.25} sx={{ mt: 0.5 }}>
              {run.result.members.map((m) => (
                <Box key={m.kind} sx={{ display: 'flex', alignItems: 'center', gap: 1 }}>
                  <Chip
                    size="small"
                    color={stateColor[m.state] ?? 'default'}
                    label={stateLabel[m.state] ?? m.state}
                  />
                  <Typography variant="body2">{title(m.kind)}</Typography>
                  {m.state === 'planned' && (
                    <Link
                      variant="caption"
                      href={withQuery(
                        pagePaths.review,
                        `lane=repairs&fixer=${encodeURIComponent(m.kind.slice(REPAIRS_PREFIX.length))}`
                      )}
                    >
                      review
                    </Link>
                  )}
                  {m.error && m.state !== 'succeeded' && (
                    <Typography
                      variant="caption"
                      sx={{ color: 'text.secondary' }}
                      noWrap
                      title={m.error}
                    >
                      {m.error}
                    </Typography>
                  )}
                </Box>
              ))}
              {run.mode === 'fix' && plans.length > 0 && (
                <Box sx={{ pt: 0.5 }}>
                  <Button
                    size="small"
                    variant="outlined"
                    disabled={applying}
                    onClick={() => void applyLowRisk()}
                  >
                    {applying
                      ? 'Applying…'
                      : `Apply low-risk rows from ${plans.length} fixer plan(s)`}
                  </Button>
                </Box>
              )}
              {applied && (
                <Alert severity="info" sx={{ mt: 0.5 }}>
                  {applied}
                </Alert>
              )}
            </Stack>
          )}
        </Box>
      )}

      <Dialog open={confirmFix} onClose={() => setConfirmFix(false)}>
        <DialogTitle>Run {group.title}?</DialogTitle>
        <DialogContent>
          <DialogContentText>
            Fix runs {chosen.size} step(s) in order and changes your library. Each step is its own
            run with its own revert. Fixers from the Repairs tab only make a plan here; you apply
            their rows afterwards.
          </DialogContentText>
        </DialogContent>
        <DialogActions>
          <Button onClick={() => setConfirmFix(false)}>Cancel</Button>
          <Button variant="contained" onClick={() => void start('fix')}>
            Fix
          </Button>
        </DialogActions>
      </Dialog>
    </Box>
  );
}

export function FixLibraryCard() {
  const [groups, setGroups] = useState<api.FixGroup[]>([]);
  const [titles, setTitles] = useState<Record<string, string>>({});
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let live = true;
    Promise.all([
      api.listFixGroups(),
      coreTasks.listDefinitions().catch(() => [] as coreTasks.TaskDefinitionWire[]),
    ])
      .then(([g, defs]) => {
        if (!live) return;
        setGroups(g);
        setTitles(Object.fromEntries(defs.map((d) => [d.kind, d.title])));
      })
      .catch(
        (e) => live && setError(e instanceof Error ? e.message : 'Failed to load the fix groups')
      )
      .finally(() => live && setLoading(false));
    return () => {
      live = false;
    };
  }, []);

  return (
    <Card sx={{ mb: 3 }}>
      <CardHeader
        title="Fix library"
        subheader="Check previews every step of a group. Fix runs its steps in order; steps that merge or remove books, cost money or rewrite audio files run only when ticked under Advanced."
      />
      <CardContent>
        {error && <Alert severity="error">{error}</Alert>}
        {loading ? (
          <CircularProgress size={24} />
        ) : (
          groups.map((g) => <GroupRow key={g.id} group={g} titles={titles} />)
        )}
      </CardContent>
    </Card>
  );
}
