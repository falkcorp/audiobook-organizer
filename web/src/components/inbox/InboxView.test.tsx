// file: web/src/components/inbox/InboxView.test.tsx
// guid: a1c6b7a4-5b0e-4b7e-9d53-0c8b6b1f7e24

import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import * as api from '../../services/api';
import type {
  CandidateResult,
  DedupCandidate,
  OperationV2,
  RepairFixer,
  ReviewItem,
  ReviewPageResponse,
  ReviewSummarySection,
} from '../../services/api';
import { mergePairAndWait } from '../../utils/mergeJobOutcome';
import { reviewBadgeCount, useReviewStore } from '../../stores/useReviewStore';
import { APPLY_READY_MAX, collectReady } from './applyReady';
import { InboxView } from './InboxView';
import { authorNameGroup, compareNames, isMergeableAuthorGroup, seriesNameGroup } from './names';

vi.mock('../../services/api');
vi.mock('../../utils/mergeJobOutcome');

const summary = (...sections: Array<Partial<ReviewSummarySection> & { id: string }>) => ({
  sections: sections.map((s) => ({ state: 'ok' as const, actionable: 1, ...s })),
  total_actionable: sections.reduce((n, s) => n + (s.actionable ?? 1), 0),
  generated_at: '',
});

const match = (id: string, o: Partial<CandidateResult> = {}): CandidateResult => ({
  book: { id, title: `Book ${id}`, author: 'Someone', file_path: `/lib/${id}`, duration_seconds: 36000 },
  candidate: {
    title: `Book ${id}`,
    author: 'Someone',
    narrator: 'Reader',
    source: 'audible',
    score: 0.97,
    asin: `B0${id}`,
    duration_sec: 36000,
  },
  candidate_hash: `h-${id}`,
  status: 'matched',
  ...o,
});
const doubtful = (id: string) => {
  const m = match(id);
  return { ...m, candidate: { ...m.candidate!, duration_sec: 3600 } };
};

const page = (results: CandidateResult[], o: Partial<ReviewPageResponse> = {}): ReviewPageResponse =>
  ({ results, total_count: results.length, offset: 0, limit: 5, generation: 'g', facets: {}, ...o }) as ReviewPageResponse;

const item = (id: string, o: Partial<ReviewItem> = {}): ReviewItem => ({
  id,
  kind: 'regroup.multidisc',
  dedup_key: id,
  folder_ref: `/lib/${id}`,
  status: 'pending',
  summary: `Folder ${id}`,
  payload: JSON.stringify({ recommendedAction: 'combine', recommendationReason: 'Two discs of one book.' }),
  created_at: '',
  updated_at: 'u1',
  ...o,
});
const items = (...list: ReviewItem[]) => ({ items: list, count: list.length, limit: 5, offset: 0, total: list.length });

const pair = (id: number, a: string, b: string): DedupCandidate =>
  ({
    id,
    entity_type: 'book',
    entity_a_id: a,
    entity_b_id: b,
    layer: 'exact',
    status: 'pending',
    band: 'CERTAIN',
    book_a: { id: a, title: `Book ${a}` },
    book_b: { id: b, title: `Book ${b}` },
  }) as unknown as DedupCandidate;

const done = (o: Partial<OperationV2> = {}) => ({ id: 'op', status: 'completed', ...o }) as OperationV2;

function Where() {
  const l = useLocation();
  return <div data-testid="where">{l.pathname + l.search}</div>;
}

function show(path = '/books/review') {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <Where />
      <Routes>
        <Route path="*" element={<InboxView />} />
      </Routes>
    </MemoryRouter>
  );
}

const needs = (el: HTMLElement) => within(el).getByTestId('needs-you').textContent ?? '';

beforeEach(() => {
  vi.resetAllMocks();
  useReviewStore.setState({ summary: undefined, summaryError: undefined, count: 0 });
  vi.mocked(api.getReviewPage).mockResolvedValue(page([]));
  vi.mocked(api.getReviewItems).mockResolvedValue(items());
  vi.mocked(api.getReviewActionCounts).mockResolvedValue({});
  vi.mocked(api.getDedupCandidates).mockResolvedValue({ candidates: [], total: 0 });
});

describe('sections', () => {
  it('shows a section only when something in it needs a decision', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(
      summary({ id: 'metadata', actionable: 0 }, { id: 'regroup', actionable: 1 })
    );
    vi.mocked(api.getReviewItems).mockResolvedValue(items(item('a')));
    show();
    expect(await screen.findByTestId('regroup-card-a')).toBeInTheDocument();
    expect(screen.queryByTestId('inbox-section-metadata')).not.toBeInTheDocument();
    expect(api.getReviewPage).not.toHaveBeenCalled();
  });

  it('says so when nothing is waiting', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'metadata', actionable: 0 }));
    show();
    expect(await screen.findByText('Nothing needs you right now.')).toBeInTheDocument();
  });

  it('gives the reason a section is off or could not be counted, and offers the name scan', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(
      summary(
        { id: 'dupes', state: 'disabled', actionable: 0, reason: { code: 'dupes_section_off', text: 'Pairs are off.' } },
        { id: 'authors', state: 'unavailable', actionable: 0, reason: { code: 'needs_scan', text: 'No scan yet.' } },
        { id: 'repairs', state: 'disabled', actionable: 0, reason: { code: 'not_configured', text: 'Hidden.' } }
      )
    );
    show();
    expect(await screen.findByText('Pairs are off.')).toBeInTheDocument();
    expect(screen.queryByText('Hidden.')).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Scan now' }));
    expect(api.refreshAuthorDuplicates).toHaveBeenCalledTimes(1);
    expect(api.refreshSeriesDuplicates).toHaveBeenCalledTimes(1);
  });

  it('shows a failed load with a retry', async () => {
    vi.mocked(api.getReviewSummary).mockRejectedValueOnce(new Error('server is down'));
    show();
    expect(await screen.findByText('server is down')).toBeInTheDocument();
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'metadata', actionable: 0 }));
    await userEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('Nothing needs you right now.')).toBeInTheDocument();
  });

  it('tells a user who may not see the whole library why it is empty', async () => {
    const reason = { code: 'owner_only', text: '' };
    vi.mocked(api.getReviewSummary).mockResolvedValue(
      summary({ id: 'metadata', state: 'disabled', actionable: 0, reason })
    );
    show();
    expect(await screen.findByText(/only its owner sees it/)).toBeInTheDocument();
  });
});

describe('every card says why it needs the owner', () => {
  it('metadata: a match that agrees, and one a check argues against', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'metadata', actionable: 2 }));
    vi.mocked(api.getReviewPage).mockResolvedValue(page([match('1'), doubtful('2')]));
    show();
    expect(needs(await screen.findByTestId('metadata-card-1'))).toMatch(/only written to the book once you approve/);
    expect(needs(screen.getByTestId('metadata-card-2'))).toMatch(/one of the checks argues against it/);
    expect(vi.mocked(api.getReviewPage).mock.calls[0][0]).toMatchObject({ preset: 'actionable', limit: 5 });
  });

  it('needs attention: a failed apply gives its reason and can be retried', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'needs_attention', actionable: 2 }));
    vi.mocked(api.getReviewItems).mockResolvedValue(
      items(item('held', { status: 'needs_attention', apply_abandoned_action: 'combine' }))
    );
    vi.mocked(api.getReviewPage).mockResolvedValue(page([match('9')]));
    vi.mocked(api.getBookOutcomes).mockResolvedValue({
      latest: { candidate_apply: { stage: 'candidate_apply', result: 'failed', reason: 'rename_blocked', at: '2026-12-20T00:00:00Z' } },
      recent_failures: [],
      archive: {},
    });
    vi.mocked(api.batchApplyFromCache).mockReturnValue(new Promise(() => {}));
    show();
    const card = await screen.findByTestId('metadata-card-9');
    await waitFor(() => expect(needs(card)).toMatch(/the files could not be renamed/));
    expect(vi.mocked(api.getReviewPage).mock.calls[0][0]).toMatchObject({ chip: 'apply_stuck' });
    await userEvent.click(within(card).getByRole('button', { name: 'Try again' }));
    expect(api.batchApplyFromCache).toHaveBeenCalledWith(['9'], undefined, {
      9: expect.objectContaining({ origin: 'row', content_hash: 'h-9' }),
    });

    const held = screen.getByTestId('regroup-card-held');
    expect(needs(held)).toMatch(/interrupted part-way/);
    vi.mocked(api.approveReviewItem).mockResolvedValue({ item: item('held'), note: 'one file was left out' });
    await userEvent.click(within(held).getByRole('button', { name: /^Approve/ }));
    await userEvent.click(within(await screen.findByRole('dialog')).getAllByRole('button').at(-1)!);
    await waitFor(() => expect(api.approveReviewItem).toHaveBeenCalledWith('held', 'combine', 'u1'));
    expect(await screen.findByText(/one file was left out/)).toBeInTheDocument();
  });

  it('folder groups: with and without a suggestion', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'regroup', actionable: 2 }));
    vi.mocked(api.getReviewItems).mockResolvedValue(
      items(item('a'), item('b', { payload: JSON.stringify({ recommendedAction: 'insufficient-evidence' }) }))
    );
    show();
    expect(needs(await screen.findByTestId('regroup-card-a'))).toMatch(/does not change which files make up a book/);
    expect(needs(screen.getByTestId('regroup-card-b'))).toMatch(/could not tell what these files are/);
  });

  it('folder groups: one suggestion at a time, with its count', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'regroup', actionable: 5 }));
    vi.mocked(api.getReviewActionCounts).mockResolvedValue({ 'version-group': 3, 'insufficient-evidence': 2 });
    vi.mocked(api.getReviewItems).mockResolvedValue(items(item('a')));
    show();
    const chips = within(await screen.findByRole('group', { name: 'Suggestion' }));
    expect(chips.getAllByRole('button')).toHaveLength(3);
    const link = chips.getByRole('button', { name: /\(3\)$/ });
    await userEvent.click(link);
    await waitFor(() =>
      expect(vi.mocked(api.getReviewItems).mock.lastCall?.[0]).toMatchObject({ action: 'version-group' })
    );
    expect(link).toHaveAttribute('aria-pressed', 'true');
    await userEvent.click(link);
    await waitFor(() => expect(vi.mocked(api.getReviewItems).mock.lastCall?.[0]).toMatchObject({ action: '' }));
  });

  it('folder groups: folds a long file list, with the count and total still shown', async () => {
    const files = Array.from({ length: 40 }, (_, i) => `/lib/a/part ${i + 1}.mp3`);
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'regroup', actionable: 1 }));
    vi.mocked(api.getReviewItems).mockResolvedValue(
      items(item('a', { payload: JSON.stringify({ recommendedAction: 'combine', files }) }))
    );
    show();
    const card = within(await screen.findByTestId('regroup-card-a'));
    expect(card.getByText('40 files')).toBeInTheDocument();
    expect(card.queryByText('part 7.mp3')).not.toBeInTheDocument();
    await userEvent.click(card.getByRole('button', { name: 'Show all 40 files' }));
    expect(card.getByText('part 40.mp3')).toBeInTheDocument();
  });

  it('jumps to a section, and offers that only when there are several', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(
      summary({ id: 'metadata', actionable: 4240 }, { id: 'regroup', actionable: 2 }, { id: 'authors', actionable: 0 })
    );
    vi.mocked(api.getReviewItems).mockResolvedValue(items(item('a')));
    show();
    const nav = within(await screen.findByRole('navigation', { name: 'Sections' }));
    expect(nav.getAllByRole('button')).toHaveLength(2);
    const scroll = vi.fn();
    document.getElementById('inbox-regroup')!.scrollIntoView = scroll;
    await userEvent.click(nav.getByRole('button', { name: /\(2\)$/ }));
    expect(scroll).toHaveBeenCalled();
  });

  it('repairs: links to the fixer whose trial is ready, and only that one', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'repairs' }));
    vi.mocked(api.listRepairFixers).mockResolvedValue([
      { id: 'fx', title: 'Fix paths', description: 'd', ready: true, last_completed_plan: { applicable: 12 } },
      { id: 'other', title: 'Nothing found', description: 'd', ready: false },
    ] as RepairFixer[]);
    show();
    const card = await screen.findByTestId('repair-card-fx');
    expect(needs(card)).toMatch(/found 12 changes/);
    expect(within(card).getByRole('link')).toHaveAttribute('href', '/books/review?lane=repairs&fixer=fx');
    expect(screen.queryByText('Nothing found')).not.toBeInTheDocument();
  });
});

describe('deciding', () => {
  it('puts a book back when its match changed while it was on screen', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'metadata' }));
    vi.mocked(api.getReviewPage).mockResolvedValue(page([match('1')]));
    vi.mocked(api.batchApplyFromCache).mockResolvedValue({ op_id: 'op', requested: 1, write_back: true });
    vi.mocked(api.pollOperationV2).mockResolvedValue(done());
    vi.mocked(api.getBookOutcomes).mockResolvedValue({
      latest: { candidate_apply: { stage: 'candidate_apply', result: 'failed', reason: 'candidate_stale', at: '2999-01-01T00:00:00Z' } },
      recent_failures: [],
      archive: {},
    });
    show();
    const card = await screen.findByTestId('metadata-card-1');
    await userEvent.click(within(card).getByRole('button', { name: 'Apply' }));
    expect(await screen.findByText(/This changed since you opened it/)).toBeInTheDocument();
    expect(await screen.findByTestId('metadata-card-1')).toBeInTheDocument();
  });

  it('keeps Undo on screen when the section count reaches 0', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValueOnce(summary({ id: 'metadata' }));
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'metadata', actionable: 0 }));
    vi.mocked(api.getReviewPage).mockResolvedValue(page([match('1')]));
    vi.mocked(api.batchApplyFromCache).mockResolvedValue({ op_id: 'op', requested: 1, write_back: true });
    vi.mocked(api.pollOperationV2).mockResolvedValue(done());
    vi.mocked(api.getBookOutcomes).mockResolvedValue({
      latest: { candidate_apply: { stage: 'candidate_apply', result: 'ok', at: '2999-01-01T00:00:00Z' } },
      recent_failures: [],
      archive: {},
    });
    show();
    await userEvent.click(await screen.findByRole('button', { name: 'Apply' }));
    await waitFor(() => expect(api.getReviewSummary).toHaveBeenCalledWith({ refresh: true }), { timeout: 3000 });
    expect(await screen.findByRole('button', { name: 'Undo' })).toBeInTheDocument();
  });

  it('drops other cards that name a book a merge just folded away', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'metadata' }, { id: 'dupes', actionable: 2 }));
    vi.mocked(api.getReviewPage).mockResolvedValue(page([match('b')]));
    vi.mocked(api.getDedupCandidates).mockResolvedValue({ candidates: [pair(1, 'a', 'b'), pair(2, 'b', 'c')], total: 2 });
    show();
    const card = await screen.findByTestId('pair-card-1');
    expect(needs(card)).not.toBe('');
    expect(await screen.findByTestId('metadata-card-b')).toBeInTheDocument();
    await userEvent.click(within(card).getByRole('button', { name: 'Keep A' }));
    await userEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Link' }));
    await waitFor(() => expect(mergePairAndWait).toHaveBeenCalledWith(1, 'a'));
    await waitFor(() => expect(screen.queryByTestId('pair-card-2')).not.toBeInTheDocument());
    expect(screen.queryByTestId('metadata-card-b')).not.toBeInTheDocument();
  });

  it('merges a name group only after the confirmation', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'authors' }));
    vi.mocked(api.getAuthorDuplicates).mockResolvedValue({
      groups: [
        {
          canonical: { id: 1, name: 'J. R. R. Tolkien', created_at: '' },
          variants: [{ id: 2, name: 'JRR Tolkien', created_at: '' }],
          book_count: 4,
        },
      ],
    });
    vi.mocked(api.getSeriesDuplicates).mockResolvedValue({ groups: [], count: 0, total_series: 0 });
    vi.mocked(api.mergeAuthors).mockResolvedValue({ id: 'op' } as api.Operation);
    vi.mocked(api.pollOperationV2).mockResolvedValue(done());
    show();
    const card = await screen.findByTestId('name-card-author-1');
    expect(needs(card)).toMatch(/one author written differently/);
    await userEvent.click(within(card).getByRole('button', { name: 'Merge' }));
    expect(api.mergeAuthors).not.toHaveBeenCalled();
    await userEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Merge' }));
    await waitFor(() => expect(api.mergeAuthors).toHaveBeenCalledWith(1, [2]));
    await waitFor(() => expect(screen.queryByTestId('name-card-author-1')).not.toBeInTheDocument());
  });

  it('opens books and matches inside the phone app', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'metadata' }));
    vi.mocked(api.getReviewPage).mockResolvedValue(page([match('1')]));
    show('/books/m/review');
    expect(await screen.findByRole('link', { name: 'Full view' })).toHaveAttribute('href', '/books/m/review/metadata');
    await userEvent.click(await screen.findByRole('button', { name: 'Other matches' }));
    expect(screen.getByTestId('where')).toHaveTextContent('/books/m/book/1?search=1');
  });
});

describe('Apply all ready', () => {
  it('sends only the matches whose checks agree, after a confirmation, and reports refusals', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'metadata', actionable: 2 }));
    vi.mocked(api.getReviewPage).mockResolvedValue(page([match('1'), doubtful('2')]));
    vi.mocked(api.batchApplyFromCache).mockResolvedValue({ op_id: 'op', requested: 1, write_back: true });
    vi.mocked(api.pollOperationV2).mockResolvedValue(
      done({ progress_message: 'complete: applied 1 of 2 (length unknown 1); not applied: Dune (length unknown)' })
    );
    show();
    await userEvent.click(await screen.findByRole('button', { name: 'Apply all ready' }));
    const dialog = await screen.findByRole('dialog');
    expect(dialog).toHaveTextContent('Apply 1 match?');
    expect(dialog).toHaveTextContent('Book 1');
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Apply 1' }));
    expect(api.batchApplyFromCache).toHaveBeenCalledWith(['1'], undefined, {
      1: expect.objectContaining({ origin: 'review_bulk', content_hash: 'h-1' }),
    });
    expect(await screen.findByText(/Applied 1 of 2.*length unknown: 1.*Not applied: Dune/)).toBeInTheDocument();
  });

  it('is offered for metadata only', async () => {
    vi.mocked(api.getReviewSummary).mockResolvedValue(summary({ id: 'regroup' }));
    vi.mocked(api.getReviewItems).mockResolvedValue(items(item('a')));
    show();
    await screen.findByTestId('regroup-card-a');
    expect(screen.queryByRole('button', { name: 'Apply all ready' })).not.toBeInTheDocument();
  });

  it('stops at the cap, pages past matches that need a look, and leaves out excluded books', async () => {
    const all = [doubtful('x'), ...Array.from({ length: 1200 }, (_, i) => match(`b${i}`))];
    vi.mocked(api.getReviewPage).mockImplementation(async (p) =>
      page(all.slice(p.offset ?? 0, (p.offset ?? 0) + 500), { total_count: all.length })
    );
    const got = await collectReady(new Set(['b0']), new AbortController().signal);
    expect(got.rows).toHaveLength(APPLY_READY_MAX);
    expect(got.pins).not.toHaveProperty('x');
    expect(got.pins).not.toHaveProperty('b0');
    expect(got.checked).toBe(APPLY_READY_MAX + 2);
    expect(got.total).toBe(1201);

    vi.mocked(api.getReviewPage).mockImplementation(async () =>
      page(all.slice(0, 500), { total_count: all.length, bulk_apply_max_items: 3 })
    );
    expect((await collectReady(new Set(), new AbortController().signal)).rows).toHaveLength(3);
  });

  it('does not call a match ready on a partly known length or an unconfirmed audio intro', async () => {
    const partial = match('1');
    partial.book.runtime_status = 'partial';
    const audio = match('2');
    audio.candidate!.transcription_runtime_check = { verdict: 'runtime_unknown', detail: 'x' };
    vi.mocked(api.getReviewPage).mockResolvedValue(page([partial, audio]));
    expect((await collectReady(new Set(), new AbortController().signal)).rows).toHaveLength(0);
  });
});

describe('names', () => {
  it('tells the same name written differently from a merely similar one', () => {
    expect(compareNames('J. R. R. Tolkien', 'JRR Tolkien').same).toBe(true);
    expect(compareNames('José Saramago', 'Jose Saramago').same).toBe(true);
    expect(compareNames('Le Guin, Ursula', 'Ursula Le Guin').same).toBe(true);
    expect(compareNames('John Smith', 'Jane Smith').same).toBe(false);
    expect(compareNames('Ann Leckie', 'Anne Leckey').same).toBe(false);
  });

  it('leaves out production companies and combined credits, as the server count does', () => {
    const g = { canonical: { id: 1, name: 'A', created_at: '' }, variants: [{ id: 2, name: 'B', created_at: '' }], book_count: 1 };
    expect(isMergeableAuthorGroup(g)).toBe(true);
    expect(isMergeableAuthorGroup({ ...g, is_production_company: true })).toBe(false);
    expect(isMergeableAuthorGroup({ ...g, split_names: ['A', 'B'] })).toBe(false);
    expect(isMergeableAuthorGroup({ ...g, variants: [] })).toBe(false);
    expect(authorNameGroup(g).doubtful).toBe(true);
  });

  it('doubts a series group credited to different authors', () => {
    const s = (id: number, author_id: number, author_name: string) => ({ id, name: 'Legacy', author_id, author_name, created_at: '' });
    expect(seriesNameGroup({ name: 'Legacy', count: 2, series: [s(1, 1, 'A B'), s(2, 2, 'C D')] })?.doubtful).toBe(true);
    expect(seriesNameGroup({ name: 'Legacy', count: 2, series: [s(1, 1, 'A B'), s(2, 1, 'A B')] })?.doubtful).toBe(false);
  });
});

describe('the badge', () => {
  it('counts the whole queue, and falls back to held items without a readable summary', () => {
    const s = summary({ id: 'metadata', actionable: 40 });
    expect(reviewBadgeCount({ summary: s, count: 3 })).toBe(40);
    expect(reviewBadgeCount({ summary: undefined, count: 3 })).toBe(3);
    s.sections[0].reason = { code: 'owner_only', text: '' };
    expect(reviewBadgeCount({ summary: s, count: 3 })).toBe(3);
  });
});
