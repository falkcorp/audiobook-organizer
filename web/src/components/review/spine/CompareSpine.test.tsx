// file: web/src/components/review/spine/CompareSpine.test.tsx
// guid: f30a6c85-2b47-4e19-93d0-8a5c1e7b402f

import { describe, expect, it, vi, beforeEach } from 'vitest';
import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { ThemeProvider } from '@mui/material/styles';
import { CompareSpine, SPINE_TWO_COLUMN_MIN, type SpineContext } from './CompareSpine';
import type { CandidateGroup } from './CompareSpine';
import { appTheme } from '../../../theme';
import * as api from '../../../services/api';
import type { CandidateResult, Config, MetadataCandidate, PathAlias } from '../../../services/api';
import type { MetadataAction } from '../reviewActions';
import type { RowState } from './rowState';
import { CandidateLoader } from './candidateLoader';
import type { CandidatesContext } from './CandidatesCard';

function makeCandidatesCtx(): CandidatesContext {
  return {
    loader: new CandidateLoader(() => new Promise(() => {})),
    apply: vi.fn(() => Promise.resolve(true)),
  };
}

// Task 7 wired PathLinks into all three CompareSpine render sites
// (GroupedCard, CompactRow, TwoColumnCard), which pulls in usePathVars()
// (formatPath.ts) and usePathAliases() (PathLinks.tsx) -- both call
// api.getConfig() independently, and CompareSpine now calls usePathAliases()
// itself rather than taking aliases as an explicit prop. Automock the module
// and supply path_aliases so the derived Windows/UNC rows have something to
// match; without this the real apiFetch call resolves via the generic {}
// fallback in src/test/setup.ts, which yields path_aliases: [] and a
// POSIX-only render (harmless for tests that don't care about path display,
// but wrong for the ones below that do).
vi.mock('../../../services/api');

const ALIASES: PathAlias[] = [
  { root: '/library/books', windows: 'W:', unc: '\\\\host\\books', smb_url: 'smb://host/books' },
];

beforeEach(() => {
  vi.mocked(api.getConfig).mockResolvedValue({ root_dir: '', path_aliases: ALIASES } as Config);
});

// These renderers were ported from MetadataReviewDialog by mechanical
// substitution, not rewritten. The tests therefore focus on the seams the
// substitution created -- dispatch instead of direct calls, accessors instead of
// closure reads -- plus the details docs/port-inventory.md says must survive.

const candidate = {
  title: 'Mistborn: The Final Empire',
  author: 'Brandon Sanderson',
  narrator: 'Michael Kramer',
  source: 'audible',
  score: 0.92,
  cover_url: 'https://example.invalid/c.jpg',
  duration_delta_sec: 120,
} as unknown as MetadataCandidate;

function row(id: string, over: Partial<CandidateResult> = {}): CandidateResult {
  return {
    book: {
      id,
      title: `Book ${id}`,
      author: 'Someone',
      cover_url: '',
      file_path: `/audio/${id}.m4b`,
      duration_seconds: 43200,
      file_size_bytes: 350 * 1048576,
      format: 'm4b',
    },
    candidate,
    status: 'matched',
    ...over,
  } as unknown as CandidateResult;
}

function makeCtx(over: Partial<SpineContext> = {}) {
  const onAction = vi.fn<(a: MetadataAction) => void>();
  const states = new Map<string, RowState>();
  const ctx: SpineContext = {
    rowState: (id) => states.get(id),
    isSelected: () => false,
    onToggleSelect: vi.fn(),
    onPreviewCover: vi.fn(),
    onAction,
    expandedId: null,
    onToggleExpand: vi.fn(),
    detailState: () => 'loaded',
    ...over,
  };
  return { ctx, onAction, states };
}

function renderSpine(ui: Parameters<typeof CompareSpine>[0]) {
  return render(
    <ThemeProvider theme={appTheme} defaultMode="dark">
      <CompareSpine {...ui} />
    </ThemeProvider>
  );
}

describe('view mode dispatch', () => {
  it('renders the mode it is asked for and records it on the container', () => {
    const { ctx } = makeCtx();
    const { rerender } = renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx });
    expect(screen.getByTestId('compare-spine')).toHaveAttribute('data-view-mode', 'compact');
    expect(screen.queryByTestId('spine-candidates-card')).not.toBeInTheDocument();

    rerender(
      <ThemeProvider theme={appTheme} defaultMode="dark">
        <CompareSpine
          rows={[row('b1')]}
          viewMode="candidates"
          ctx={ctx}
          candidates={makeCandidatesCtx()}
        />
      </ThemeProvider>
    );
    expect(screen.getByTestId('spine-candidates-card')).toBeInTheDocument();
  });

  it('explains an empty spine rather than rendering a blank box', () => {
    const { ctx } = makeCtx();
    renderSpine({ rows: [], viewMode: 'compact', ctx, emptyMessage: 'Nothing left to review.' });
    expect(screen.getByText('Nothing left to review.')).toBeInTheDocument();
  });

  it('shows a loading state instead of the empty copy while a load is in flight', () => {
    // Before this prop existed the spine had no way to tell "still fetching"
    // from "fetched, and there is nothing", so a slow server rendered as an
    // empty queue.
    const { ctx } = makeCtx();
    renderSpine({
      rows: [],
      viewMode: 'compact',
      ctx,
      emptyMessage: 'Nothing left to review.',
      loading: true,
    });
    expect(screen.getByTestId('spine-loading')).toBeInTheDocument();
    expect(screen.queryByText('Nothing left to review.')).not.toBeInTheDocument();
  });

  it('says nothing at all when the load failed', () => {
    // The panel owns the error message. The empty copy is a claim about the
    // server's answer, so it may not be made when there is no answer.
    const { ctx } = makeCtx();
    renderSpine({
      rows: [],
      viewMode: 'compact',
      ctx,
      emptyMessage: 'Nothing left to review.',
      errored: true,
    });
    expect(screen.queryByText('Nothing left to review.')).not.toBeInTheDocument();
    expect(screen.queryByTestId('spine-empty')).not.toBeInTheDocument();
  });

  it('still renders loaded rows even if a later refresh failed', () => {
    // `errored` suppresses only the EMPTY branch. Rows already on screen are
    // real and must survive a failed refresh.
    const { ctx } = makeCtx();
    renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx, errored: true });
    expect(screen.getByTestId('compare-spine')).toBeInTheDocument();
  });
});

describe('actions are dispatched, not performed', () => {
  it.each(['compact', 'two-column'] as const)('offers to replace a kept author in the %s row', async (viewMode) => {
    const user = userEvent.setup();
    const { ctx, onAction } = makeCtx();
    const r = row('b1');
    r.book.other_authors = [{ id: 7, name: 'Old Name' }];
    renderSpine({ rows: [r], viewMode, ctx: { ...ctx, expandedId: 'b1' } });
    await user.click(screen.getByRole('checkbox', { name: /^Replace author Old Name with/ }));
    expect(onAction).toHaveBeenCalledWith({
      lane: 'metadata',
      type: 'replaceAuthors',
      id: 'b1',
      authorIds: [7],
    });
  });

  it('emits apply/reject/skip from the compact row', async () => {
    const user = userEvent.setup();
    const { ctx, onAction } = makeCtx();
    renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx });

    await user.click(screen.getByRole('button', { name: 'Apply' }));
    expect(onAction).toHaveBeenCalledWith({ lane: 'metadata', type: 'apply', id: 'b1' });

    await user.click(screen.getByRole('button', { name: 'Reject' }));
    expect(onAction).toHaveBeenCalledWith({ lane: 'metadata', type: 'reject', id: 'b1' });

    await user.click(screen.getByRole('button', { name: 'Skip' }));
    expect(onAction).toHaveBeenCalledWith({ lane: 'metadata', type: 'skip', id: 'b1' });
  });

  it('distinguishes skip from unskip, which the dialog could not', () => {
    // The dialog's single `handleSkip` toggled 'skipped' <-> 'pending' (:592),
    // so the Skip button and the "Skipped" chip called the same function and
    // meant opposite things. Splitting them is the port's one semantic change,
    // and this is the assertion that it happened.
    const { ctx, onAction } = makeCtx({ rowState: () => 'skipped' });
    renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx });

    const chip = screen.getByText('Skipped');
    chip.click();
    expect(onAction).toHaveBeenCalledWith({ lane: 'metadata', type: 'unskip', id: 'b1' });
    expect(onAction).not.toHaveBeenCalledWith({ lane: 'metadata', type: 'skip', id: 'b1' });
  });

  it('offers undo on a rejected row', async () => {
    const user = userEvent.setup();
    const { ctx, onAction } = makeCtx({ rowState: () => 'rejected' });
    renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx });

    await user.click(screen.getByText('Rejected — click to undo'));
    expect(onAction).toHaveBeenCalledWith({ lane: 'metadata', type: 'unreject', id: 'b1' });
  });
});

describe('row state governs what can be done', () => {
  it('hides the action buttons on a closed row', () => {
    // `isRowActionable` says applied and rejected are closed. The buttons must
    // actually disappear, not merely be ignored on click.
    const { ctx } = makeCtx({ rowState: () => 'applied' });
    renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx });
    expect(screen.queryByRole('button', { name: 'Apply' })).not.toBeInTheDocument();
    expect(screen.getByText('Applied')).toBeInTheDocument();
  });

  it('keeps a skipped row actionable', () => {
    // The asymmetry from rowState.ts, verified where it actually matters: a
    // reviewer who skipped something must be able to come back and apply it.
    const { ctx } = makeCtx({ rowState: () => 'skipped' });
    renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx });
    expect(screen.getByRole('button', { name: 'Apply' })).toBeInTheDocument();
  });

  it('disables selection on a closed row', () => {
    const { ctx } = makeCtx({ rowState: () => 'rejected' });
    renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx });
    expect(screen.getByRole('checkbox')).toBeDisabled();
  });
});

describe('what the reviewer must be able to see', () => {
  it('shows the match, its score, and its provider', () => {
    const { ctx } = makeCtx();
    renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx });
    expect(screen.getByText('Mistborn: The Final Empire')).toBeInTheDocument();
    // A unitless match score: scores are additive and routinely exceed 100.
    expect(screen.getByText('92')).toBeInTheDocument();
    expect(screen.queryByText('92%')).not.toBeInTheDocument();
    expect(screen.getByText('audible')).toBeInTheDocument();
  });

  it('warns when the runtimes disagree by more than ten minutes', () => {
    // Carried from the dialog. A large runtime gap usually means an abridgement
    // or the wrong book, and it is the cheapest signal that an otherwise
    // high-scoring match is wrong.
    const { ctx } = makeCtx();
    // A fresh candidate, NOT a mutation of the shared one: `row()` hands every
    // fixture the same object reference, so mutating it here would leak a
    // one-hour runtime gap into every other test in this file and make the
    // suite order-dependent.
    const mismatched = row('b1', {
      candidate: { ...candidate, duration_delta_sec: -3600 } as MetadataCandidate,
    });
    renderSpine({ rows: [mismatched], viewMode: 'compact', ctx });
    expect(screen.getByText(/runtime differs by 1h 0m/)).toBeInTheDocument();
  });

  it.each([
    ['fragment', /file fragment/],
    ['runtime_mismatch', /transcription matches, runtime does not/],
    ['runtime_unknown', /runtime unverified/],
  ] as const)('shows a chip for a withheld transcription match (%s)', (verdict, label) => {
    // The audio intro matched but the runtime did not confirm it: the row must
    // say so, not look like an ordinary candidate.
    const { ctx } = makeCtx();
    const flagged = row('b1', {
      candidate: {
        ...candidate,
        transcription_runtime_check: { verdict, detail: 'about 1h00m of a 10h00m book' },
      } as MetadataCandidate,
    });
    renderSpine({ rows: [flagged], viewMode: 'compact', ctx });
    expect(screen.getByTestId('transcription-runtime-chip')).toHaveTextContent(label);
  });

  it('shows no transcription runtime chip without a check', () => {
    const { ctx } = makeCtx();
    renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx });
    expect(screen.queryByTestId('transcription-runtime-chip')).not.toBeInTheDocument();
  });

  it("warns when a candidate is longer than a partial runtime's files can hold", () => {
    // Two files with one never measured: the book has no total runtime, so the
    // candidate's duration_delta_sec is 0 and the ten-minute chip stays silent.
    // The files' size still caps the runtime, and a 14 h candidate is past it.
    const { ctx } = makeCtx();
    const base = row('b1');
    const partial = row('b1', {
      book: {
        ...base.book,
        duration_seconds: undefined,
        runtime_status: 'partial',
        runtime_lower_bound_seconds: 480,
        runtime_upper_bound_seconds: 8000,
      },
      candidate: { ...candidate, duration_sec: 52920, duration_delta_sec: 0 } as MetadataCandidate,
    });
    renderSpine({ rows: [partial], viewMode: 'compact', ctx });
    expect(
      screen.getByText(/runtime longer than the files can hold \(at most 2h 13m\)/)
    ).toBeInTheDocument();
    expect(screen.queryByText(/runtime differs by/)).not.toBeInTheDocument();
  });

  it('does not warn when a partial runtime candidate is within the bound', () => {
    const { ctx } = makeCtx();
    const base = row('b1');
    const partial = row('b1', {
      book: {
        ...base.book,
        duration_seconds: undefined,
        runtime_status: 'partial',
        runtime_lower_bound_seconds: 480,
        runtime_upper_bound_seconds: 8000,
      },
      candidate: { ...candidate, duration_sec: 3000, duration_delta_sec: 0 } as MetadataCandidate,
    });
    renderSpine({ rows: [partial], viewMode: 'compact', ctx });
    expect(screen.queryByText(/longer than the files can hold/)).not.toBeInTheDocument();
  });

  it('marks a book with no match, distinctly from one with an error', () => {
    const { ctx } = makeCtx();
    renderSpine({
      rows: [
        row('b1', { candidate: undefined, status: 'no_match' }),
        row('b2', { candidate: undefined, status: 'error' }),
      ],
      viewMode: 'compact',
      ctx,
    });
    expect(screen.getByText('No match found')).toBeInTheDocument();
    expect(screen.getByText('Error (no reason recorded)')).toBeInTheDocument();
  });
});

describe('grouped results', () => {
  const group: CandidateGroup = {
    key: 'g1',
    candidate,
    results: [row('b1'), row('b2'), row('b3')],
  };

  it('renders a group as one card naming how many files share the match', () => {
    // A group is several books competing for ONE candidate. Rendering it as a
    // row per book would repeat the candidate and imply each book had its own.
    const { ctx } = makeCtx();
    renderSpine({ rows: [], groups: [group], viewMode: 'compact', ctx });
    expect(screen.getByText('3 files matched to the same book')).toBeInTheDocument();
  });

  it('groups render regardless of view mode', () => {
    const { ctx } = makeCtx();
    renderSpine({ rows: [], groups: [group], viewMode: 'two-column', ctx });
    expect(screen.getByText('3 files matched to the same book')).toBeInTheDocument();
  });

  it('rejects the whole group in one action, not one per book', async () => {
    const user = userEvent.setup();
    const { ctx, onAction } = makeCtx();
    renderSpine({ rows: [], groups: [group], viewMode: 'compact', ctx });

    await user.click(screen.getByRole('button', { name: /reject all/i }));
    expect(onAction).toHaveBeenCalledWith({
      lane: 'metadata',
      type: 'rejectGroup',
      ids: ['b1', 'b2', 'b3'],
    });
  });

  it('lets a book be separated from its group', async () => {
    const user = userEvent.setup();
    const { ctx, onAction } = makeCtx();
    renderSpine({ rows: [], groups: [group], viewMode: 'compact', ctx });

    const [first] = screen.getAllByRole('button', { name: /separate from group/i });
    await user.click(first);
    expect(onAction).toHaveBeenCalledWith({ lane: 'metadata', type: 'ungroup', id: 'b1' });
  });

  it('excludes already-decided books from the group bulk actions', () => {
    // `actionableIds` filters by isRowActionable. A group where one book was
    // already applied must not re-apply it.
    const decided = new Map<string, RowState>([['b2', 'applied']]);
    const { ctx, onAction } = makeCtx({ rowState: (id) => decided.get(id) });
    renderSpine({ rows: [], groups: [group], viewMode: 'compact', ctx });

    screen.getByRole('button', { name: /reject all/i }).click();
    expect(onAction).toHaveBeenCalledWith({
      lane: 'metadata',
      type: 'rejectGroup',
      ids: ['b1', 'b3'],
    });
  });
});

describe('the score derivation while the row is still an index row', () => {
  // The lane shows index rows (no breakdown) before their detail fetch
  // answers. The spine resolves `ctx.detailState` per row -- like `rowState`
  // -- and hands it to the evidence section, so a pending row says it is
  // loading rather than that the candidate was scored without a derivation.
  const slim = row('s1'); // `candidate` has no score_breakdown

  it('shows the loading note on a two-column card whose detail is pending', () => {
    const { ctx } = makeCtx({ detailState: () => 'pending' });
    renderSpine({ rows: [slim], viewMode: 'two-column', ctx });
    const section = screen.getByTestId('evidence-section');
    expect(within(section).getByText(/loading the score derivation/i)).toBeInTheDocument();
    expect(within(section).queryByText(/without a recorded derivation/i)).not.toBeInTheDocument();
  });

  it('shows the failure note once the detail fetch failed', () => {
    const { ctx } = makeCtx({ detailState: () => 'failed' });
    renderSpine({ rows: [slim], viewMode: 'two-column', ctx });
    const section = screen.getByTestId('evidence-section');
    expect(within(section).getByText(/could not be loaded/i)).toBeInTheDocument();
    expect(within(section).queryByRole('progressbar')).not.toBeInTheDocument();
  });

  it('says a loaded candidate has no derivation only once it is loaded', () => {
    const { ctx } = makeCtx({ detailState: () => 'loaded' });
    renderSpine({ rows: [slim], viewMode: 'two-column', ctx });
    const section = screen.getByTestId('evidence-section');
    expect(within(section).getByText(/without a recorded derivation/i)).toBeInTheDocument();
  });

  it('asks per row, so a loaded row next to a pending one renders its own state', () => {
    const states: Record<string, 'pending' | 'loaded'> = { s1: 'pending', s2: 'loaded' };
    const { ctx } = makeCtx({ detailState: (id) => states[id] ?? 'loaded' });
    renderSpine({ rows: [slim, row('s2')], viewMode: 'two-column', ctx });
    const sections = screen.getAllByTestId('evidence-section');
    expect(within(sections[0]).getByText(/loading the score derivation/i)).toBeInTheDocument();
    expect(within(sections[1]).getByText(/without a recorded derivation/i)).toBeInTheDocument();
  });

  it('threads the state into the expanded compact row too', () => {
    const { ctx } = makeCtx({ detailState: () => 'pending', expandedId: 's1' });
    renderSpine({ rows: [slim], viewMode: 'compact', ctx });
    const section = screen.getByTestId('evidence-section');
    expect(within(section).getByText(/loading the score derivation/i)).toBeInTheDocument();
  });
});

describe('expansion is compact-only', () => {
  it('expands the row the context names', () => {
    const { ctx } = makeCtx({ expandedId: 'b1' });
    renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx });
    // The expanded detail adds a "Current" / "Proposed" comparison that the
    // collapsed row does not have.
    expect(screen.getByText('Current')).toBeInTheDocument();
  });

  it('asks the owner to toggle rather than holding the state itself', async () => {
    const user = userEvent.setup();
    const onToggleExpand = vi.fn();
    const { ctx } = makeCtx({ onToggleExpand });
    renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx });

    // The title cell holds "Book b1 -> <strong>Mistborn...</strong>", so the
    // book title is split across elements; match on the substring instead.
    await user.click(screen.getByText(/Book b1/));
    expect(onToggleExpand).toHaveBeenCalledWith('b1');
  });
});

describe('candidates mode', () => {
  it('makes the spine the container the query resolves against', () => {
    // If `container-type` lands on the row instead of the spine, the query
    // measures a box that is already as wide as the spine and the collapse never
    // fires. jsdom does not evaluate container queries, so this asserts the
    // declaration is on the right element; whether it reflows is a browser
    // question for the visual harness.
    const { ctx } = makeCtx();
    renderSpine({
      rows: [row('b1')],
      viewMode: 'candidates',
      ctx,
      candidates: makeCandidatesCtx(),
    });
    const spine = screen.getByTestId('compare-spine');
    expect(getComputedStyle(spine).containerType).toBe('inline-size');
  });

  it('collapses below the spine width, not the window width', () => {
    // The bug being fixed: the dialog's two-column card has no responsive
    // collapse at all, so beside a queue rail on a laptop both columns squish.
    // A media query cannot fix it -- the window is wide while the spine is not.
    expect(SPINE_TWO_COLUMN_MIN).toBe(700);
    const { ctx } = makeCtx();
    renderSpine({
      rows: [row('b1')],
      viewMode: 'candidates',
      ctx,
      candidates: makeCandidatesCtx(),
    });
    expect(screen.getByTestId('spine-candidates-card')).toBeInTheDocument();
  });

  it('shows the cached candidate at once, before the full list arrives', () => {
    const { ctx } = makeCtx();
    renderSpine({
      rows: [row('b1')],
      viewMode: 'candidates',
      ctx,
      candidates: makeCandidatesCtx(),
    });
    const card = screen.getByTestId('spine-candidates-card');
    expect(within(card).getByText('Mistborn: The Final Empire')).toBeInTheDocument();
  });

  it('falls back to the two-column card when the spine has no search wiring', () => {
    const { ctx } = makeCtx();
    renderSpine({ rows: [row('b1')], viewMode: 'candidates', ctx });
    expect(screen.queryByTestId('spine-candidates-card')).not.toBeInTheDocument();
    expect(screen.getByText('Mistborn: The Final Empire')).toBeInTheDocument();
  });
});

describe('candidate-less rows', () => {
  // 18,881 rows read "Error: Unknown": the two-column card called every
  // candidate-less row that was not no_match an error, and the unreviewable
  // bucket's rows are not errors and carry no error_message.
  it.each([
    ['no_candidates', 'No candidates cached'],
    ['resolved_no_candidates', 'Reviewed — no candidate left'],
    ['no_match', 'No match found'],
  ] as const)('labels %s for what it is in every view', (status, label) => {
    const { ctx } = makeCtx();
    for (const viewMode of ['compact', 'two-column'] as const) {
      const { unmount } = renderSpine({
        rows: [row('b1', { candidate: undefined, status })],
        viewMode,
        ctx,
      });
      const chip = screen.getByTestId('no-candidate-chip');
      expect(chip).toHaveTextContent(label);
      expect(chip).not.toHaveTextContent('Unknown');
      unmount();
    }
  });

  it('shows the server reason for a decode error', () => {
    const { ctx } = makeCtx();
    renderSpine({
      rows: [
        row('b1', {
          candidate: undefined,
          status: 'decode_error',
          error_message: 'stored candidate will not decode: bad json',
        }),
      ],
      viewMode: 'two-column',
      ctx,
    });
    expect(screen.getByTestId('no-candidate-chip')).toHaveTextContent('bad json');
  });
});

describe('manual and retry search on rows', () => {
  // 6,099 "No candidates cached" rows had no visible way forward on the spine:
  // the only search buttons were icons in the rail's list, under its chips.
  it.each(['compact', 'two-column'] as const)(
    'offers both on a candidate-less %s row and calls the lane with the book id',
    async (viewMode) => {
      const onManualSearch = vi.fn();
      const onRetrySearch = vi.fn();
      const { ctx } = makeCtx({ onManualSearch, onRetrySearch });
      renderSpine({
        rows: [row('b1', { candidate: undefined, status: 'no_candidates' })],
        viewMode,
        ctx,
      });
      await userEvent.click(screen.getByRole('button', { name: /search manually/i }));
      await userEvent.click(screen.getByRole('button', { name: /retry search/i }));
      expect(onManualSearch).toHaveBeenCalledWith('b1');
      expect(onRetrySearch).toHaveBeenCalledWith('b1');
      // The compact row toggles its detail on click; the buttons must not.
      expect(ctx.onToggleExpand).not.toHaveBeenCalled();
    }
  );

  it('offers them in the expanded detail and as icons on a matched row', () => {
    const { ctx } = makeCtx({
      onManualSearch: vi.fn(),
      onRetrySearch: vi.fn(),
      expandedId: 'b1',
    });
    renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx });
    expect(screen.getByTestId('expanded-search-actions')).toBeInTheDocument();
    expect(
      screen.getByRole('button', { name: /search metadata manually for/i })
    ).toBeInTheDocument();
  });

  it('hides them when the spine has no search wiring', () => {
    const { ctx } = makeCtx();
    renderSpine({
      rows: [row('b1', { candidate: undefined, status: 'no_candidates' })],
      viewMode: 'compact',
      ctx,
    });
    expect(screen.queryByTestId('row-manual-search')).not.toBeInTheDocument();
  });

  it('hides them on a decided row', () => {
    const { ctx, states } = makeCtx({ onManualSearch: vi.fn(), onRetrySearch: vi.fn() });
    states.set('b1', 'applied');
    renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx });
    expect(screen.queryByTestId('row-manual-search')).not.toBeInTheDocument();
  });
});

describe('book info on every card', () => {
  const info = {
    narrator: 'Reader Person',
    series: 'Saga',
    series_position: '2',
    asin: 'B000TEST01',
    file_count: 12,
    format: 'm4b',
    file_size_bytes: 1073741824 * 2,
  };
  it('shows the book-info block in the two-column card', () => {
    const { ctx } = makeCtx();
    const r = row('b1');
    renderSpine({ rows: [{ ...r, book: { ...r.book, ...info } }], viewMode: 'two-column', ctx });
    const panel = screen.getByTestId('book-info-panel');
    expect(panel).toHaveTextContent('Narrated by Reader Person');
    expect(panel).toHaveTextContent('Series: Saga');
    expect(panel).toHaveTextContent('ASIN B000TEST01');
    expect(panel).toHaveTextContent('12 files');
  });

  it('summarises the book on the collapsed compact row', () => {
    const { ctx } = makeCtx();
    const r = row('b1');
    renderSpine({ rows: [{ ...r, book: { ...r.book, ...info } }], viewMode: 'compact', ctx });
    const line = screen.getByTestId('book-summary-line');
    expect(line).toHaveTextContent('narr. Reader Person');
    expect(line).toHaveTextContent('2.0 GB');
    expect(line).toHaveTextContent('12 files');
  });
});

describe('dual path display (Task 7)', () => {
  it('renders the stored iTunes path and the derived windows path side by side', async () => {
    // A row whose stored iTunes path disagrees with what file_path derives to.
    // Both must show: the stored line is provenance (where iTunes recorded the
    // file), the derived line is a transform of current belief (what the app
    // thinks file_path is now), and the disagreement is a corruption signal a
    // reviewer needs to see -- not redundancy to be collapsed away.
    //
    // The compact row's file-path lines live inside the expanded "Current"
    // detail (CompareSpine.tsx :546), not the collapsed row -- so this must
    // expand b1 to reach them.
    const { ctx } = makeCtx({ expandedId: 'b1' });
    renderSpine({
      rows: [
        row('b1', {
          book: {
            id: 'b1',
            title: 'Book b1',
            author: 'Someone',
            cover_url: '',
            file_path: '/library/books/Author/Title/x.m4b',
            itunes_path: 'W:\\itunes\\Old Location\\x.m4b',
            duration_seconds: 43200,
            file_size_bytes: 350 * 1048576,
            format: 'm4b',
          },
        }),
      ],
      viewMode: 'compact',
      ctx,
    });

    // The stored line: still blue, still "Stored path:"-prefixed -- untouched by
    // Task 7.
    expect(await screen.findByText(/Stored path: W:\\itunes\\Old Location/)).toBeInTheDocument();
    // The derived line: plain, unprefixed, a transform of file_path via the
    // configured alias. Neither line is the other.
    expect(screen.getByText(/^W:\\Author\\Title\\x\.m4b$/)).toBeInTheDocument();
  });

  it('threads pathAliases through so the Windows and UNC rows actually render', async () => {
    // The POSIX row renders regardless of whether aliases ever arrive (see
    // PathLinks.test.tsx), so asserting only the POSIX row would pass even if
    // CompareSpine never wired usePathAliases() through to a render site at
    // all. Only the Windows/UNC rows are proof the alias actually matched.
    // Exercises TwoColumnCard (site 3) -- the coexistence test above already
    // covers CompactRow (site 2).
    const { ctx } = makeCtx();
    renderSpine({
      rows: [
        row('b1', {
          book: {
            id: 'b1',
            title: 'Book b1',
            author: 'Someone',
            cover_url: '',
            file_path: '/library/books/Author/Title/x.m4b',
            duration_seconds: 43200,
            file_size_bytes: 350 * 1048576,
            format: 'm4b',
          },
        }),
      ],
      viewMode: 'two-column',
      ctx,
    });

    expect(await screen.findByRole('button', { name: 'Copy Windows path' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Copy UNC path' })).toBeInTheDocument();
  });

  it('threads pathAliases through GroupedCard so the Windows and UNC rows render', async () => {
    // GroupedCard (site 1) is reached only via `groups`, never `rows` -- the
    // 'grouped results' describe block above renders groups too, but never
    // asserts on path output, so a regression that dropped
    // pathAliases={pathAliases} from just the GroupedCard call site
    // (CompareSpine.tsx :1071) would pass every other test in this file. The
    // two-column test above covers site 3 and the coexistence test covers
    // site 2 (CompactRow); neither renders a group.
    const { ctx } = makeCtx();
    const group: CandidateGroup = {
      key: 'g1',
      candidate,
      results: [
        row('b1', {
          book: {
            id: 'b1',
            title: 'Book b1',
            author: 'Someone',
            cover_url: '',
            file_path: '/library/books/Author/Title/y.m4b',
            duration_seconds: 43200,
            file_size_bytes: 350 * 1048576,
            format: 'm4b',
          },
        }),
      ],
    };
    renderSpine({ rows: [], groups: [group], viewMode: 'compact', ctx });

    expect(await screen.findByRole('button', { name: 'Copy Windows path' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Copy UNC path' })).toBeInTheDocument();
  });
});

describe('every candidate in place', () => {
  it('compact and two-column rows open the full candidate card without switching view', async () => {
    const user = userEvent.setup();
    const { ctx } = makeCtx({ expandedId: 'b1' });
    renderSpine({ rows: [row('b1')], viewMode: 'compact', ctx, candidates: makeCandidatesCtx() });
    expect(screen.queryByTestId('spine-candidates-card')).not.toBeInTheDocument();
    await user.click(screen.getByTestId('other-candidates-toggle'));
    expect(screen.getByTestId('spine-candidates-card')).toBeInTheDocument();
  });

  it('the toggle is absent when the spine has no candidates loader', () => {
    const { ctx } = makeCtx();
    renderSpine({ rows: [row('b1')], viewMode: 'two-column', ctx });
    expect(screen.queryByTestId('other-candidates-toggle')).not.toBeInTheDocument();
  });
});
