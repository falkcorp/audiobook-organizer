// file: web/src/components/inbox/sectionBodies.tsx
// guid: 083d3712-acdb-40b2-80bc-4753a133d503
//
// What each section of the review queue shows: its cards, from the source the
// server counted. A body loads only what it is about to show and asks for more
// in place.

import { useMemo, useState, type ComponentType } from 'react';
import { Button, Stack } from '@mui/material';
import {
  getAuthorDuplicates,
  getBookOutcomes,
  getDedupCandidates,
  getReviewActionCounts,
  getReviewItems,
  getReviewPage,
  getSeriesDuplicates,
  listHeldImports,
  listRepairFixers,
  type CandidateResult,
} from '../../services/api';
import { memberEntries, parsePayload } from '../../lib/reviewPayload';
import { isApplicable, refusalText } from '../../mobile/applyQueue';
import { LoadFrame } from '../../mobile/components';
import { HeldCard } from './HeldCard';
import { useLoad } from '../../mobile/useLoad';
import { ApplyAllReady } from './ApplyAllReady';
import { MatchResults } from './MatchResults';
import { MetadataCard } from './MetadataCard';
import { NameCard } from './NameCard';
import { authorNameGroup, isMergeableAuthorGroup, isMergeableSeriesGroup, seriesNameGroup } from './names';
import { PairCard } from './PairCard';
import { RegroupCard } from './RegroupCard';
import { RepairCard } from './RepairCard';
import { ShowMore } from './ShowMore';
import { NoteBar } from './NoteBar';
import { SuggestionChips } from './SuggestionChips';
import type { SectionId } from './sections';
import { useMatchApply, type MatchApply } from './useMatchApply';

export interface BodyProps {
  /** How many the server counted, for "N more". */
  count: number;
  /** Books merged away this visit: a card naming one is dropped, whatever section it is in. */
  gone: ReadonlySet<string>;
  /**
   * Something was decided here. The queue recounts, keeps this section on screen
   * even at 0 (its results and Undo stay reachable), and drops cards naming the
   * books in `goneIds`.
   */
  onActed: (goneIds?: string[]) => void;
  onNote: (ok: boolean, text: string) => void;
}

const FIRST = 5;
const STEP = 10;

function usePaging() {
  const [shown, setShown] = useState(FIRST);
  return { shown, more: () => setShown((n) => n + STEP) };
}

function useSkips<K>() {
  const [skipped, setSkipped] = useState<K[]>([]);
  return { skipped, skip: (k: K) => setSkipped((s) => [...s, k]) };
}

function ApplyNote({ m }: { m: MatchApply }) {
  return <NoteBar note={m.note ? { ok: false, text: m.note } : undefined} onClose={m.clearNote} />;
}

function MetadataBody({ gone, onActed }: BodyProps) {
  const { shown, more } = usePaging();
  const m = useMatchApply(onActed);
  const passed = new Set([...m.skipped, ...m.applying]);
  const list = useLoad(
    (signal) =>
      getReviewPage(
        { preset: 'actionable', skipped: m.skipped, applying: m.applying, limit: shown },
        signal
      ),
    [shown, m.skipped.join(','), m.applying.join(',')]
  );
  const rows = (list.data?.results ?? []).filter(
    (r) => isApplicable(r) && !passed.has(r.book.id) && !gone.has(r.book.id)
  );
  const refresh = () => {
    list.reload();
    onActed();
  };
  return (
    <Stack spacing={1.5}>
      <ApplyAllReady exclude={passed} onStarted={() => onActed()} onFinished={refresh} />
      <ApplyNote m={m} />
      <LoadFrame
        loading={list.loading}
        error={list.error}
        empty={rows.length === 0}
        emptyText="Nothing left here."
        onRetry={list.reload}
      >
        {rows.slice(0, shown).map((r) => (
          <MetadataCard
            key={r.book.id}
            row={r}
            busy={m.busy}
            onApply={(drop) => void m.apply(r, drop)}
            onSkip={() => m.skip(r.book.id)}
            onNoMatch={() => void m.noMatch(r.book.id)}
            onChanged={refresh}
          />
        ))}
      </LoadFrame>
      <ShowMore left={(list.data?.total_count ?? 0) - rows.length} busy={list.loading} onMore={more} />
      <MatchResults results={m.results} onUndo={(id) => void m.undo(id)} />
    </Stack>
  );
}

function StuckCard({ row, m }: { row: CandidateResult; m: MatchApply }) {
  const id = row.book.id;
  const last = useLoad(() => getBookOutcomes(id, 'candidate_apply'), [id]);
  const o = last.data?.latest.candidate_apply;
  const when = o ? ` on ${new Date(o.at).toLocaleDateString()}` : '';
  const why = o && o.result === 'failed' ? `: ${refusalText(o)}` : '';
  return (
    <MetadataCard
      row={row}
      busy={m.busy}
      needs={{
        warn: true,
        text: `You approved this match, but applying it failed${when}${why}. It is not tried again on its own. "Try again" runs the same apply once more.`,
      }}
      applyLabel="Try again"
      onApply={(drop) => void m.apply(row, drop)}
      onSkip={() => m.skip(id)}
      onNoMatch={() => void m.noMatch(id)}
    />
  );
}

function AttentionBody({ gone, onActed, onNote }: BodyProps) {
  const { shown, more } = usePaging();
  const { skipped, skip } = useSkips<string>();
  const m = useMatchApply(onActed);
  const passed = new Set([...m.skipped, ...m.applying]);
  const held = useLoad(
    (signal) => getReviewItems({ status: 'needs_attention', limit: shown + skipped.length }, { signal }),
    [shown, skipped.length]
  );
  const stuck = useLoad(
    (signal) => getReviewPage({ chip: 'apply_stuck', limit: shown + passed.size }, signal),
    [shown, passed.size]
  );
  const items = (held.data?.items ?? []).filter((it) => !skipped.includes(it.id));
  const rows = (stuck.data?.results ?? []).filter((r) => !passed.has(r.book.id) && !gone.has(r.book.id));
  const shownItems = items.slice(0, shown);
  const shownRows = rows.slice(0, Math.max(0, shown - shownItems.length));
  const left =
    (held.data?.total ?? 0) -
    skipped.length +
    (stuck.data?.total_count ?? 0) -
    passed.size -
    shownItems.length -
    shownRows.length;
  return (
    <Stack spacing={1.5}>
      <ApplyNote m={m} />
      <LoadFrame
        loading={held.loading || stuck.loading}
        error={held.error ?? stuck.error}
        empty={shownItems.length + shownRows.length === 0}
        emptyText="Nothing left here."
        onRetry={() => {
          held.reload();
          stuck.reload();
        }}
      >
        {shownItems.map((item) => (
          <RegroupCard
            key={`${item.id}-${item.updated_at}`}
            item={item}
            onDone={(text) => {
              onNote(true, text);
              held.reload();
              onActed();
            }}
            onError={(text) => {
              onNote(false, text);
              held.reload();
            }}
            onSkip={() => skip(item.id)}
          />
        ))}
        {shownRows.map((r) => (
          <StuckCard key={r.book.id} row={r} m={m} />
        ))}
      </LoadFrame>
      <ShowMore left={left} busy={held.loading || stuck.loading} onMore={more} />
      <MatchResults results={m.results} onUndo={(id) => void m.undo(id)} />
    </Stack>
  );
}

function DupesBody({ gone, onActed, onNote }: BodyProps) {
  const { shown, more } = usePaging();
  const { skipped, skip } = useSkips<number>();
  const list = useLoad(
    (signal) =>
      getDedupCandidates(
        {
          entity_type: 'book',
          status: 'pending',
          band: 'CERTAIN',
          include_books: true,
          include_breakdown: true,
          limit: shown + skipped.length,
        },
        { signal }
      ),
    [shown, skipped.length]
  );
  const pairs = (list.data?.candidates ?? [])
    .filter((c) => !skipped.includes(c.id) && !gone.has(c.entity_a_id) && !gone.has(c.entity_b_id))
    .slice(0, shown);
  return (
    <Stack spacing={1.5}>
      <LoadFrame
        loading={list.loading}
        error={list.error}
        empty={pairs.length === 0}
        emptyText="Nothing left here."
        onRetry={list.reload}
      >
        {pairs.map((c) => (
          <PairCard
            key={c.id}
            c={c}
            onDone={(text, goneId) => {
              onNote(true, text);
              list.reload();
              onActed(goneId ? [goneId] : undefined);
            }}
            onError={(text) => {
              onNote(false, text);
              list.reload();
            }}
            onSkip={() => skip(c.id)}
          />
        ))}
      </LoadFrame>
      <ShowMore
        left={(list.data?.total ?? 0) - skipped.length - pairs.length}
        busy={list.loading}
        onMore={more}
      />
    </Stack>
  );
}

function RegroupBody({ gone, onActed, onNote }: BodyProps) {
  const { shown, more } = usePaging();
  const { skipped, skip } = useSkips<string>();
  const [action, setAction] = useState('');
  const counts = useLoad(async (signal) => getReviewActionCounts(signal));
  const list = useLoad(
    (signal) => getReviewItems({ action, limit: shown + skipped.length }, { signal }),
    [action, shown, skipped.length]
  );
  const items = (list.data?.items ?? [])
    .filter(
      (it) =>
        !skipped.includes(it.id) &&
        !memberEntries(parsePayload(it.payload)).some((e) => e.bookId && gone.has(e.bookId))
    )
    .slice(0, shown);
  return (
    <Stack spacing={1.5}>
      <SuggestionChips counts={counts.data} value={action} onChange={setAction} />
      <LoadFrame
        loading={list.loading}
        error={list.error}
        empty={items.length === 0}
        emptyText="Nothing left here."
        onRetry={list.reload}
      >
        {items.map((item) => (
          <RegroupCard
            key={`${item.id}-${item.updated_at}`}
            item={item}
            onDone={(text) => {
              onNote(true, text);
              list.reload();
              counts.reload();
              onActed();
            }}
            onError={(text) => {
              onNote(false, text);
              list.reload();
            }}
            onSkip={() => skip(item.id)}
          />
        ))}
      </LoadFrame>
      <ShowMore
        left={(list.data?.total ?? 0) - skipped.length - items.length}
        busy={list.loading}
        onMore={more}
      />
    </Stack>
  );
}

function AuthorsBody({ onActed, onNote }: BodyProps) {
  const { shown, more } = usePaging();
  const { skipped, skip } = useSkips<string>();
  // Read once: a merge drops the server's scan result, so a second read would
  // come back empty with the rest of the groups still undecided.
  const list = useLoad(async () => {
    const [a, s] = await Promise.all([getAuthorDuplicates(), getSeriesDuplicates()]);
    return [
      ...(a.groups ?? []).filter(isMergeableAuthorGroup).map(authorNameGroup),
      ...(s.groups ?? []).filter(isMergeableSeriesGroup).flatMap((g) => seriesNameGroup(g) ?? []),
    ];
  });
  const open = useMemo(
    () => (list.data ?? []).filter((g) => !skipped.includes(g.key)),
    [list.data, skipped]
  );
  return (
    <Stack spacing={1.5}>
      <LoadFrame
        loading={list.loading}
        error={list.error}
        empty={open.length === 0}
        emptyText="Nothing left here."
        onRetry={list.reload}
      >
        {open.slice(0, shown).map((g) => (
          <NameCard
            key={g.key}
            group={g}
            onDone={(text) => {
              onNote(true, text);
              skip(g.key);
              onActed();
            }}
            onError={(text) => onNote(false, text)}
            onSkip={() => skip(g.key)}
          />
        ))}
      </LoadFrame>
      <ShowMore left={open.length - shown} onMore={more} />
    </Stack>
  );
}

function RepairsBody() {
  const { shown, more } = usePaging();
  const list = useLoad((signal) => listRepairFixers({ signal }));
  const ready = (list.data ?? []).filter((f) => f.ready && f.permitted !== false);
  return (
    <Stack spacing={1.5}>
      <LoadFrame
        loading={list.loading}
        error={list.error}
        empty={ready.length === 0}
        emptyText="Nothing left here."
        onRetry={list.reload}
      >
        {ready.slice(0, shown).map((f) => (
          <RepairCard key={f.id} fixer={f} />
        ))}
      </LoadFrame>
      <ShowMore left={ready.length - shown} onMore={more} />
    </Stack>
  );
}

function HeldBody({ onActed, onNote }: BodyProps) {
  const { shown, more } = usePaging();
  const [waiting, setWaiting] = useState(false);
  const list = useLoad(
    (signal) => listHeldImports({ show: waiting ? 'waiting' : 'needs', limit: Math.min(shown, 200) }, signal),
    [waiting, shown]
  );
  const items = list.data?.items ?? [];
  const downloads = list.data?.waiting ?? 0;
  return (
    <Stack spacing={1.5}>
      <LoadFrame
        loading={list.loading}
        error={list.error}
        empty={items.length === 0}
        emptyText="Nothing left here."
        onRetry={list.reload}
      >
        {items.map((h) => (
          <HeldCard
            key={h.id}
            item={h}
            onDone={(text) => {
              onNote(true, text);
              list.reload();
              onActed();
            }}
            onError={(text) => onNote(false, text)}
          />
        ))}
      </LoadFrame>
      <ShowMore left={(list.data?.total ?? 0) - items.length} busy={list.loading} onMore={more} />
      {(waiting || downloads > 0) && (
        <Button onClick={() => setWaiting(!waiting)} sx={{ alignSelf: 'flex-start' }}>
          {waiting
            ? 'Back to what needs a look'
            : `Show ${downloads.toLocaleString()} still downloading (they come in on their own)`}
        </Button>
      )}
    </Stack>
  );
}

/** Keyed by section, so one added to SECTION_IDS without cards fails to compile. */
export const SECTION_BODIES: Record<SectionId, ComponentType<BodyProps>> = {
  metadata: MetadataBody,
  needs_attention: AttentionBody,
  dupes: DupesBody,
  regroup: RegroupBody,
  authors: AuthorsBody,
  repairs: RepairsBody,
  held: HeldBody,
};
