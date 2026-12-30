// file: web/src/components/inbox/InboxView.tsx
// guid: 9c8856fe-674c-4f1f-a216-853383378456
//
// The unified review queue: everything waiting on the owner, one section per
// source, on the desktop Review page and in the phone app. The sections and
// their order come from GET /review/summary; a section with nothing to decide is
// not shown (docs/plans/2026-12-20-unified-review-queue.md).

import { useCallback, useEffect, useRef, useState } from 'react';
import { Link as RouterLink } from 'react-router';
import { Alert, Box, Button, Chip, Stack, Typography } from '@mui/material';
import {
  refreshAuthorDuplicates,
  refreshSeriesDuplicates,
  type ReviewSummarySection,
} from '../../services/api';
import { LoadFrame } from '../../mobile/components';
import { errorText } from '../../mobile/useLoad';
import { useReviewStore } from '../../stores/useReviewStore';
import { NoteBar, type Note } from './NoteBar';
import { SECTION_BODIES, type BodyProps } from './sectionBodies';
import { fullViewPath, isSectionId, SECTIONS, type SectionId } from './sections';
import { useInboxNav } from './useInboxNav';

/** Wait for a burst of decisions to end before recounting. */
const RECOUNT_DELAY_MS = 800;

/** Keeps a section's heading clear of the sticky top bar when it is jumped to. */
const SECTION_SX = { scrollMarginTop: 'calc(72px + env(safe-area-inset-top))' };

function jumpTo(id: SectionId) {
  document.getElementById(`inbox-${id}`)?.scrollIntoView?.({ block: 'start' });
}

/** How long a section stays in view while the ones above it are still loading. */
const HOLD_MS = 10_000;

/**
 * Jumps to a section and holds it there while the cards above it load and push
 * it down, until the reader does anything or HOLD_MS passes. Returns the release.
 */
function holdAt(id: SectionId, content: HTMLElement | null): () => void {
  jumpTo(id);
  if (!content || typeof ResizeObserver === 'undefined') return () => {};
  const watch = new ResizeObserver(() => jumpTo(id));
  const events = ['wheel', 'touchstart', 'pointerdown', 'keydown'] as const;
  const release = () => {
    watch.disconnect();
    clearTimeout(timer);
    events.forEach((e) => window.removeEventListener(e, release));
  };
  const timer = setTimeout(release, HOLD_MS);
  events.forEach((e) => window.addEventListener(e, release, { passive: true }));
  watch.observe(content);
  return release;
}

function SectionHeader({ id, count }: { id: SectionId; count?: number }) {
  const { phone } = useInboxNav();
  const s = SECTIONS[id];
  const full = fullViewPath(id, phone);
  return (
    <Box>
      <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
        <Typography variant="h6" component="h2">
          {s.label}
        </Typography>
        {count !== undefined && <Chip size="small" label={count.toLocaleString()} />}
        {full && (
          <Button size="small" component={RouterLink} to={full} sx={{ ml: 'auto !important' }}>
            Full view
          </Button>
        )}
      </Stack>
      <Typography variant="body2" color="text.secondary">
        {s.waiting}
      </Typography>
    </Box>
  );
}

function ScanNames({ onNote }: { onNote: BodyProps['onNote'] }) {
  const [busy, setBusy] = useState(false);
  const scan = async () => {
    setBusy(true);
    try {
      await Promise.all([refreshAuthorDuplicates(), refreshSeriesDuplicates()]);
      onNote(true, 'Scanning author and series names. The groups show up here when it finishes.');
    } catch (e) {
      onNote(false, errorText(e));
      setBusy(false);
    }
  };
  return (
    <Button color="inherit" size="small" disabled={busy} onClick={() => void scan()}>
      {busy ? 'Scanning…' : 'Scan now'}
    </Button>
  );
}

function Section(props: BodyProps & { section: ReviewSummarySection; id: SectionId; acted: boolean; focused: boolean }) {
  const { section, id, acted, focused, ...body } = props;
  const Body = SECTION_BODIES[id];
  const counted = section.state === 'ok';
  if (acted || (counted && (focused || section.actionable > 0))) {
    return (
      <Stack spacing={1.5} component="section" id={`inbox-${id}`} sx={SECTION_SX} data-testid={`inbox-section-${id}`}>
        <SectionHeader id={id} count={counted ? section.actionable : undefined} />
        <Body {...body} />
      </Stack>
    );
  }
  if (counted || section.reason?.code === 'not_configured') return null;
  return (
    <Stack spacing={1} component="section" id={`inbox-${id}`} sx={SECTION_SX} data-testid={`inbox-section-${id}`}>
      <SectionHeader id={id} />
      <Alert
        severity={section.reason?.code === 'error' ? 'warning' : 'info'}
        action={section.reason?.code === 'needs_scan' ? <ScanNames onNote={body.onNote} /> : undefined}
      >
        {section.reason?.text ?? 'This section could not be counted.'}
      </Alert>
    </Stack>
  );
}

/**
 * `focus` scrolls to one section when the queue has loaded (`?section=`), and
 * shows it even with nothing to decide.
 */
export function InboxView({ focus }: { focus?: SectionId | null }) {
  const summary = useReviewStore((s) => s.summary);
  const error = useReviewStore((s) => s.summaryError);
  const loadSummary = useReviewStore((s) => s.loadSummary);
  const [acted, setActed] = useState<ReadonlySet<SectionId>>(new Set());
  const [gone, setGone] = useState<ReadonlySet<string>>(new Set());
  const [note, setNote] = useState<Note>();
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  const content = useRef<HTMLDivElement>(null);

  useEffect(() => {
    void loadSummary();
    return () => clearTimeout(timer.current);
  }, [loadSummary]);

  const onActed = useCallback(
    (id: SectionId, goneIds?: string[]) => {
      setActed((s) => (s.has(id) ? s : new Set([...s, id])));
      if (goneIds?.length) setGone((g) => new Set([...g, ...goneIds]));
      clearTimeout(timer.current);
      timer.current = setTimeout(() => void loadSummary(true), RECOUNT_DELAY_MS);
    },
    [loadSummary]
  );
  const onNote = useCallback((ok: boolean, text: string) => setNote({ ok, text }), []);

  const loaded = !!summary;
  useEffect(() => {
    if (!loaded || !focus) return;
    return holdAt(focus, content.current);
  }, [loaded, focus]);

  const sections = summary?.sections ?? [];
  const ownerOnly = sections.length > 0 && sections.every((s) => s.reason?.code === 'owner_only');
  const waiting = sections.flatMap((s) =>
    isSectionId(s.id) && s.state === 'ok' && s.actionable > 0 ? [{ id: s.id, n: s.actionable }] : []
  );
  const clear =
    loaded && !ownerOnly && !focus && acted.size === 0 && summary.total_actionable === 0;

  return (
    <Stack ref={content} spacing={3} data-testid="inbox-view">
      <NoteBar note={note} onClose={() => setNote(undefined)} />
      <LoadFrame
        loading={!loaded}
        error={loaded ? undefined : error}
        empty={!loaded}
        onRetry={() => void loadSummary()}
      >
        {ownerOnly && (
          <Alert severity="info">
            This queue covers the whole library, so only its owner sees it here. The other review
            views show what you can decide.
          </Alert>
        )}
        {clear && (
          <Typography color="text.secondary" sx={{ textAlign: 'center', py: 4 }}>
            Nothing needs you right now.
          </Typography>
        )}
        {waiting.length > 1 && (
          <Stack component="nav" aria-label="Sections" direction="row" spacing={0.5} useFlexGap sx={{ flexWrap: 'wrap' }}>
            {waiting.map(({ id, n }) => (
              <Chip key={id} label={`${SECTIONS[id].label} (${n.toLocaleString()})`} onClick={() => jumpTo(id)} />
            ))}
          </Stack>
        )}
        {!ownerOnly &&
          sections.map((s) =>
            isSectionId(s.id) ? (
              <Section
                key={s.id}
                id={s.id}
                section={s}
                acted={acted.has(s.id)}
                focused={focus === s.id}
                count={s.actionable}
                gone={gone}
                onNote={onNote}
                onActed={(ids) => onActed(s.id as SectionId, ids)}
              />
            ) : null
          )}
      </LoadFrame>
    </Stack>
  );
}
