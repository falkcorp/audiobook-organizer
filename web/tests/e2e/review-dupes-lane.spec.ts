// file: web/tests/e2e/review-dupes-lane.spec.ts
// guid: 47849aa3-3814-42c5-81aa-299a39fb5384

// End-to-end coverage for the dupes lane of /review.
//
// This spec used to drive UnifiedDedupTab at /dedup, which Phase 7 deleted. It
// was rewritten rather than removed: /review had NO e2e coverage at all, so
// deleting the suite that covered the surface it replaces would have traded
// five passing tests for a blind spot on the screen this whole project built.
//
// The mocks survived the move untouched -- both surfaces call the same
// /api/v1/dedup/* endpoints, and the comparison drawer is literally the same
// component. What changed is the route, the wrapper test id, and the removal of
// a feature flag that no longer exists.
//
// The one test genuinely deleted is the legacy-view toggle, whose subject
// (sessionStorage.dedup_show_legacy) is gone. In its place: a deep-link test,
// covering the defect where /review?book=<id> opened the metadata lane and left
// the dupes lane's server-side filter unreachable.

import { test, expect, type Page } from '@playwright/test';
import { setupPhase2Interactive } from './utils/test-helpers';
import { bookPath, dedupPath, paths, reviewLanePath, reviewPath } from './utils/paths';

const MOCK_CANDIDATE = {
  id: 42,
  entity_type: 'book',
  entity_a_id: '01ABCDEFGHIJKLMNOPQRSTUV01',
  entity_b_id: '01ABCDEFGHIJKLMNOPQRSTUV02',
  layer: 'embedding',
  similarity: 0.95,
  status: 'pending',
  created_at: '2026-01-01T00:00:00Z',
  updated_at: '2026-01-01T00:00:00Z',
  // UnifiedDedupTab fetches candidates with include_books=true and renders each
  // side from candidate.book_a / candidate.book_b — there is no per-book
  // getBook() fan-out. Without these the rows render "(missing book — …)"
  // instead of a title, which is what every assertion here used to trip on.
  book_a: {
    id: '01ABCDEFGHIJKLMNOPQRSTUV01',
    title: 'Foundation',
    author_name: 'Isaac Asimov',
    file_path: '/mnt/bigdata/books/audiobook-organizer/Foundation/Foundation.mp3',
    asin: 'B002V0QC4Q',
    isbn13: '9780553293357',
    cover_url: '',
    narrator: 'Scott Brick',
  },
  book_b: {
    id: '01ABCDEFGHIJKLMNOPQRSTUV02',
    title: 'Foundation (Duplicate)',
    author_name: 'Isaac Asimov',
    file_path: '/mnt/bigdata/books/audiobook-organizer/Foundation2/Foundation.m4b',
  },
  band: 'CERTAIN',
  score: 98.0,
  score_breakdown: {
    score: 98.0,
    band: 'CERTAIN',
    formula: 'v2',
    // Real wire shape: these are the JSON tags on unified.Signal in
    // internal/dedup/unified/score.go. This mock previously sent
    // {value, weight, primary}, none of which the backend emits -- so the e2e
    // suite was exercising a payload production never produces, and the
    // blank evidence panel in production stayed invisible to it.
    signals: [
      {
        kind: 'exact_file',
        raw: 1.0,
        confidence: 0.99,
        evidence: 'Exact file hash match',
      },
      {
        kind: 'embedding_high',
        raw: 0.97,
        confidence: 0.85,
        evidence: 'High embedding similarity',
      },
    ],
  },
};

const MOCK_STATS = {
  stats: [
    { entity_type: 'book', layer: 'embedding', status: 'pending', count: 5 },
    { entity_type: 'book', layer: 'exact', status: 'pending', count: 2 },
  ],
};

const MOCK_BREAKDOWN = {
  candidate: MOCK_CANDIDATE,
  book_a: {
    id: MOCK_CANDIDATE.entity_a_id,
    title: 'Foundation',
    author_name: 'Isaac Asimov',
    files: [
      {
        id: 'file-01',
        file_path: '/mnt/bigdata/books/audiobook-organizer/Foundation/Foundation.mp3',
        format: 'mp3',
        bitrate: 128,
        file_size: 52000000,
        duration: 3600,
      },
    ],
  },
  book_b: {
    id: MOCK_CANDIDATE.entity_b_id,
    title: 'Foundation (Duplicate)',
    author_name: 'Isaac Asimov',
    files: [
      {
        id: 'file-02',
        file_path: '/mnt/bigdata/books/audiobook-organizer/Foundation2/Foundation.m4b',
        format: 'm4b',
        bitrate: 64,
        file_size: 30000000,
        duration: 3595,
      },
    ],
  },
};

// The candidate row identifies its books by a title link to /library/<id>.
// Matching on the href keeps the assertion pinned to this exact candidate
// without depending on the raw ULID being rendered as text (it is not — the
// UI only shows the last 8 characters, and then only when the book is missing).
function bookALink(page: Page) {
  return page.locator(`a[href="${bookPath(MOCK_CANDIDATE.entity_a_id)}"]`).first();
}

// The per-row info IconButton (aria-label="Open comparison for candidate <id>")
// was replaced by a labelled "Compare" Button with no candidate-specific label,
// so scope the lookup to the row that holds Book A's link.
function compareButton(page: Page) {
  // Scoped by the row's own test id rather than by table semantics -- the lane
  // renders cards in the two-column and auto view modes, where there is no row.
  return page
    .locator(`[data-testid="dupes-row-${MOCK_CANDIDATE.id}"]`)
    .getByRole('button', { name: /compare/i });
}

async function mockDedupRoutes(page: Page) {
  // Stats endpoint.
  await page.route('**/api/v1/dedup/stats', (route) => {
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ data: MOCK_STATS }),
    });
  });

  // Candidates endpoint — handle with/without band param.
  await page.route('**/api/v1/dedup/candidates**', (route) => {
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        data: { candidates: [MOCK_CANDIDATE], total: 1 },
      }),
    });
  });

  // Breakdown endpoint.
  await page.route('**/api/v1/dedup/candidates/42/breakdown', (route) => {
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ data: MOCK_BREAKDOWN }),
    });
  });

  // Rescore endpoint (not exercised in this flow but prevents 404 noise).
  await page.route('**/api/v1/dedup/rescore', (route) => {
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        data: { inspected: 7, skipped: 0, changed: 1, applied: true, band_deltas: {} },
      }),
    });
  });

  // Scan endpoint.
  await page.route('**/api/v1/dedup/scan', (route) => {
    route.fulfill({
      status: 202,
      contentType: 'application/json',
      body: JSON.stringify({ data: { op_id: 'op-test-123', type: 'dedup.full-scan' } }),
    });
  });
}

test.describe('the dupes lane of /review', () => {
  test('renders the rail, the band filter and the candidate table', async ({ page }) => {
    await setupPhase2Interactive(page);
    await mockDedupRoutes(page);

    await page.goto(reviewLanePath('dupes'));
    await page.waitForLoadState('domcontentloaded');

    await expect(page.locator('[data-testid="dupes-rail"]')).toBeVisible();

    // The band filter, asserted through its chips. UnifiedDedupTab wrapped these
    // in a `band-filter-bar` element; the lane puts them straight in the rail,
    // which the assertion above already covers -- so the chips ARE the filter.
    await expect(page.locator('[data-testid="band-chip-CERTAIN"]')).toBeVisible();
    await expect(page.locator('[data-testid="band-chip-HIGH"]')).toBeVisible();
    await expect(page.locator('[data-testid="band-chip-MEDIUM"]')).toBeVisible();
    await expect(page.locator('[data-testid="band-chip-REVIEW"]')).toBeVisible();
  });

  test('clicking the Acoustic layer chip filters the list to the count on the chip', async ({
    page,
  }) => {
    await setupPhase2Interactive(page);
    await mockDedupRoutes(page);
    // Registered after the shared mocks, so it wins. Two pending pairs, one per
    // layer. The unfiltered list holds both and the acoustid-filtered list is
    // the subset with layer acoustid, as the server's would be.
    const acoustic = {
      ...MOCK_CANDIDATE,
      id: 43,
      layer: 'acoustid',
      entity_a_id: '01ABCDEFGHIJKLMNOPQRSTUV03',
      entity_b_id: '01ABCDEFGHIJKLMNOPQRSTUV04',
      book_a: { ...MOCK_CANDIDATE.book_a, id: '01ABCDEFGHIJKLMNOPQRSTUV03', title: 'Second Foundation' },
      book_b: { ...MOCK_CANDIDATE.book_b, id: '01ABCDEFGHIJKLMNOPQRSTUV04', title: 'Second Foundation (Duplicate)' },
    };
    const all = [MOCK_CANDIDATE, acoustic];
    await page.route('**/api/v1/dedup/stats', (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          data: {
            stats: [
              { entity_type: 'book', layer: 'embedding', status: 'pending', count: 1 },
              { entity_type: 'book', layer: 'acoustid', status: 'pending', count: 1 },
            ],
          },
        }),
      })
    );
    await page.route('**/api/v1/dedup/candidates?**', (route) => {
      const layer = new URL(route.request().url()).searchParams.get('layer');
      const rows = layer ? all.filter((c) => c.layer === layer) : all;
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ data: { candidates: rows, total: rows.length } }),
      });
    });

    await page.goto(reviewLanePath('dupes'));
    await page.waitForLoadState('domcontentloaded');

    const chip = page.locator('[data-testid="layer-chip-acoustid"]');
    await expect(chip).toHaveText('Acoustic (1)');
    await expect(page.locator('[data-testid="layer-chip-all"]')).toHaveText('All layers (2)');
    await expect(page.locator('[data-testid="dupes-row-42"]')).toBeVisible();
    await expect(page.locator('[data-testid="dupes-row-43"]')).toBeVisible();
    await expect(page.locator('[data-testid="dupes-total"]')).toContainText('2 candidates match');

    await chip.click();
    await expect(page.locator('[data-testid="dupes-row-43"]')).toBeVisible();
    await expect(page.locator('[data-testid="dupes-row-42"]')).toHaveCount(0);
    await expect(page.locator('[data-testid="dupes-total"]')).toContainText('1 candidate match');
    // Deep links: the chosen layer is mirrored to the address bar.
    await expect(page).toHaveURL(/[?&]layer=acoustid(&|$)/);
  });

  test('filtering by CERTAIN band updates the table', async ({ page }) => {
    await setupPhase2Interactive(page);
    await mockDedupRoutes(page);

    await page.goto(reviewLanePath('dupes'));
    await page.waitForLoadState('domcontentloaded');

    // Wait for the band filter to be ready.
    await expect(page.locator('[data-testid="band-chip-CERTAIN"]')).toBeVisible();

    // Click CERTAIN band — should set band param in URL and re-fetch.
    await page.locator('[data-testid="band-chip-CERTAIN"]').click();
    await expect(page).toHaveURL(/band=CERTAIN/);

    // Candidate row should still be visible (mock returns same data).
    await expect(bookALink(page)).toBeVisible();
  });

  test('opens the comparison drawer from a candidate row', async ({ page }) => {
    await setupPhase2Interactive(page);
    await mockDedupRoutes(page);

    await page.goto(reviewLanePath('dupes'));
    await page.waitForLoadState('domcontentloaded');

    // Wait for table to populate.
    await expect(bookALink(page)).toBeVisible({ timeout: 10000 });

    // Click the info icon button for the first candidate row.
    await compareButton(page).click();

    // Drawer should open.
    await expect(page.locator('[data-testid="candidate-compare-drawer"]')).toBeVisible();
    await expect(page.locator('text=Candidate #42')).toBeVisible();
  });

  test('score breakdown renders in drawer', async ({ page }) => {
    await setupPhase2Interactive(page);
    await mockDedupRoutes(page);

    await page.goto(reviewLanePath('dupes'));
    await page.waitForLoadState('domcontentloaded');

    await expect(bookALink(page)).toBeVisible({ timeout: 10000 });
    await compareButton(page).click();
    await expect(page.locator('[data-testid="candidate-compare-drawer"]')).toBeVisible();

    // Switch to "Score Breakdown" tab inside the drawer.
    await page.locator('[data-testid="drawer-tab-breakdown"]').click();

    // Breakdown panel should render with signal data.
    //
    // ScoreBreakdownPanel was promoted to the shared EvidencePanel, which names
    // its test ids by EVIDENCE KIND rather than by lane. Dedup's score is a
    // noisy-OR product over per-signal confidences plus bounded boosts, so it
    // renders the `confidence` view. See src/components/review/evidence/types.ts.
    await expect(page.locator('[data-testid="evidence-confidence"]')).toBeVisible();
    // No share bar, on any lane: a product does not decompose into shares.
    await expect(page.locator('[data-testid="evidence-stacked-bar"]')).toHaveCount(0);
    // Scoped to the panel. An unscoped `text=Exact file hash` matched exactly
    // one element only while the row chip and the panel disagreed about what to
    // call this signal ("exact file" vs "Exact file hash"). Consolidating the
    // three label maps on 2026-09-01 made both say the same thing, so the bare
    // locator now resolves to two elements and fails strict mode.
    await expect(
      page.locator('[data-testid="evidence-confidence"]').getByText('Exact file hash')
    ).toBeVisible();
    // The same label reaches the row chip, from the same map.
    await expect(page.locator('[data-testid="signal-chip-exact_file"]')).toHaveText(
      'Exact file hash'
    );
    // The calibrated confidence, not the raw measurement -- the mock sends
    // raw 1.0 / confidence 0.99, so a mapping that read `raw` would show 100%.
    await expect(page.locator('[data-testid="signal-confidence-exact_file"]')).toHaveText('99%');
  });

  test('a ?book= deep link opens the dupes lane, filtered server-side', async ({ page }) => {
    // The defect this covers: /review opened the metadata lane regardless of the
    // URL, and because each lane only fetches while it is the visible one, the
    // dupes lane stayed inactive and never applied the entity filter. The link
    // worked, the filter worked, and the two could not reach each other.
    let entityFiltered = false;
    await setupPhase2Interactive(page);
    await mockDedupRoutes(page);
    await page.route('**/api/v1/dedup/candidates**', (route) => {
      if (route.request().url().includes(`entity_id=${MOCK_CANDIDATE.entity_a_id}`)) {
        entityFiltered = true;
      }
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ data: { candidates: [MOCK_CANDIDATE], total: 1 } }),
      });
    });

    await page.goto(reviewPath(`book=${MOCK_CANDIDATE.entity_a_id}`));
    await page.waitForLoadState('domcontentloaded');

    // Arrived on dupes without anyone clicking a lane tab.
    await expect(page.locator('[data-testid="dupes-rail"]')).toBeVisible();
    await expect(page.locator('[data-testid="dupes-deeplink-banner"]')).toBeVisible();
    await expect.poll(() => entityFiltered).toBe(true);
  });
  test('the Clusters view joins connected pairs into one card and links it with the chosen primary', async ({
    page,
  }) => {
    // Pair 42 joins books 01 and 02 (MOCK_CANDIDATE); pair 44 joins 02 and 05,
    // so the three books are one connected component.
    const third = {
      ...MOCK_CANDIDATE,
      id: 44,
      entity_a_id: MOCK_CANDIDATE.entity_b_id,
      entity_b_id: '01ABCDEFGHIJKLMNOPQRSTUV05',
      book_a: MOCK_CANDIDATE.book_b,
      book_b: { ...MOCK_CANDIDATE.book_b, id: '01ABCDEFGHIJKLMNOPQRSTUV05', title: 'Foundation (Third)' },
    };
    let linkBody: { book_ids?: string[]; primary_book_id?: string } | null = null;
    await setupPhase2Interactive(page);
    await mockDedupRoutes(page);
    await page.route('**/api/v1/dedup/candidates?**', (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ data: { candidates: [MOCK_CANDIDATE, third], total: 2 } }),
      })
    );
    await page.route('**/api/v1/dedup/candidates/link-cluster', (route) => {
      linkBody = route.request().postDataJSON();
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          data: { status: 'merged', merged_books: 3, candidates_updated: 2 },
        }),
      });
    });

    await page.goto(reviewLanePath('dupes'));
    await page.waitForLoadState('domcontentloaded');
    await expect(page.locator('[data-testid="dupes-row-42"]')).toBeVisible();

    // The third toggle position reads Clusters (it said Candidates).
    await page.getByRole('button', { name: 'Clusters' }).click();
    const card = page.locator(`[data-testid="dupes-cluster-${MOCK_CANDIDATE.entity_a_id}"]`);
    await expect(card).toBeVisible();
    await expect(page.locator('[data-testid="dupes-row-42"]')).toHaveCount(0);
    await expect(card.getByRole('radio', { name: /as the primary/ })).toHaveCount(3);
    await expect(card.getByRole('button', { name: 'Remove from cluster' })).toHaveCount(3);

    await card.getByRole('radio', { name: 'Keep Foundation (Third) as the primary' }).check();
    await card.getByRole('button', { name: 'Link cluster' }).click();
    await page.locator('[data-testid="cluster-link-confirm-btn"]').click();

    await expect.poll(() => linkBody?.primary_book_id).toBe('01ABCDEFGHIJKLMNOPQRSTUV05');
    expect(linkBody?.book_ids).toHaveLength(3);
  });
});

// -- Legacy dedup URLs redirect into Review ----------------------------------
//
// Replaces dedup.spec.ts's "Dedup Tab Navigation": /dedup, /dedup/labels,
// /authors/dedup and /books/dedup redirect into Review. Since F9-03 the server
// answers them (internal/books/ui_redirects.go, the old DedupRedirect table):
// it maps ?tab= to a Review lane and keeps ?book= and ?band=. One test per row of
// the mapping table; each asserts the final URL and that the target is visibly
// selected.

async function mockRedirectTargets(page: Page) {
  await setupPhase2Interactive(page);
  await mockDedupRoutes(page);
  const json = (body: unknown) => ({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({ data: body }),
  });
  const plan = (id: string) => ({
    operation_id: `plan-${id}`,
    status: 'completed',
    queued_at: '2026-10-01T00:00:00Z',
    completed_at: '2026-10-01T00:01:00Z',
    total: 0,
    applicable: 0,
  });
  await page.route('**/api/v1/repairs', (route) =>
    route.fulfill(
      json({
        fixers: [
          { id: 'dedup.merge-versions', title: 'Merge versions', description: '', last_plan: plan('m') },
          { id: 'reconcile.missing-files', title: 'Relink missing files to files on disk', description: '', last_plan: plan('r') },
          { id: 'fragment-consolidation', title: 'Merge chapter files into their book', description: '', last_plan: plan('s') },
        ],
      })
    )
  );
  await page.route('**/api/v1/repairs/*/plans/*/rows**', (route) =>
    route.fulfill(
      json({
        plan_op_id: 'plan',
        fixer_id: 'fx',
        planned_at: '2026-10-01T00:00:00Z',
        filter: 'applicable',
        offset: 0,
        limit: 50,
        total: 0,
        applicable: 0,
        skipped_by_kind: {},
        rows: [],
      })
    )
  );
}

/** The path + query the page is on, origin dropped. */
function finalUrl(page: Page): string {
  const u = new URL(page.url());
  return u.pathname + u.search;
}

/** Poll for the URL rather than read it once: the lane may still be settling. */
async function expectFinalUrl(page: Page, expected: string) {
  await expect.poll(() => finalUrl(page)).toBe(expected);
}

test.describe('legacy dedup URLs redirect into Review', () => {
  test.beforeEach(async ({ page }) => {
    await mockRedirectTargets(page);
  });

  test('/dedup lands on the exact layer of the Duplicates lane', async ({ page }) => {
    await page.goto(paths.dedup);
    await expect(page.getByTestId('dupes-rail')).toBeVisible();
    await expectFinalUrl(page, reviewPath('lane=dupes&layer=exact'));
    await expect(page.getByRole('tab', { name: /duplicates/i })).toHaveAttribute('aria-selected', 'true');
    await expect(page.getByTestId('layer-chip-exact')).toHaveClass(/MuiChip-filled/);
  });

  for (const path of [paths.authorsDedup, paths.booksDedup]) {
    test(`${path} lands like /dedup`, async ({ page }) => {
      await page.goto(path);
      await expect(page.getByTestId('dupes-rail')).toBeVisible();
      await expectFinalUrl(page, reviewPath('lane=dupes&layer=exact'));
    });
  }

  for (const tab of ['books', 'book-duplicates']) {
    test(`/dedup?tab=${tab} lands on the exact layer`, async ({ page }) => {
      await page.goto(dedupPath(`tab=${tab}`));
      await expect(page.getByTestId('dupes-rail')).toBeVisible();
      await expectFinalUrl(page, reviewPath('lane=dupes&layer=exact'));
      await expect(page.getByTestId('layer-chip-exact')).toHaveClass(/MuiChip-filled/);
    });
  }

  test('/dedup?tab=embedding lands on the Duplicates lane, all layers', async ({ page }) => {
    await page.goto(dedupPath('tab=embedding'));
    await expect(page.getByTestId('dupes-rail')).toBeVisible();
    await expectFinalUrl(page, reviewLanePath('dupes'));
    await expect(page.getByTestId('layer-chip-all')).toHaveClass(/MuiChip-filled/);
  });

  test('/dedup?tab=acoustic selects the Acoustic chip', async ({ page }) => {
    await page.goto(dedupPath('tab=acoustic'));
    await expect(page.getByTestId('dupes-rail')).toBeVisible();
    await expectFinalUrl(page, reviewPath('lane=dupes&layer=acoustid'));
    await expect(page.getByTestId('layer-chip-acoustid')).toHaveClass(/MuiChip-filled/);
  });

  test('/dedup?tab=authors opens the Authors & series lane on Authors', async ({ page }) => {
    await page.goto(dedupPath('tab=authors'));
    await expect(page.getByTestId('authors-rail')).toBeVisible();
    await expectFinalUrl(page, reviewLanePath('authors'));
    await expect(page.getByRole('tab', { name: 'Authors & series' })).toHaveAttribute('aria-selected', 'true');
    await expect(page.getByTestId('authors-subview-authors')).toHaveAttribute('aria-pressed', 'true');
  });

  test('/dedup?tab=series selects Series', async ({ page }) => {
    await page.goto(dedupPath('tab=series'));
    await expectFinalUrl(page, reviewPath('lane=authors&view=series'));
    await expect(page.getByRole('tab', { name: 'Authors & series' })).toHaveAttribute('aria-selected', 'true');
    await expect(page.getByTestId('authors-subview-series')).toHaveAttribute('aria-pressed', 'true');
  });

  test('/dedup?tab=ai selects AI scans', async ({ page }) => {
    await page.goto(dedupPath('tab=ai'));
    await expectFinalUrl(page, reviewPath('lane=authors&view=ai'));
    await expect(page.getByRole('tab', { name: 'Authors & series' })).toHaveAttribute('aria-selected', 'true');
    await expect(page.getByTestId('authors-subview-ai')).toHaveAttribute('aria-pressed', 'true');
  });

  test('/dedup?tab=reconcile preselects the Missing files fixer', async ({ page }) => {
    await page.goto(dedupPath('tab=reconcile'));
    await expect(page.getByTestId('repairs-rail')).toBeVisible();
    await expectFinalUrl(page, reviewPath('lane=repairs&fixer=reconcile.missing-files'));
    await expect(page.getByTestId('repairs-fixer-reconcile.missing-files')).toHaveClass(/Mui-selected/);
  });

  test('/dedup?tab=split-books preselects the chapter-file fixer (the Split Books fixer is retired)', async ({ page }) => {
    await page.goto(dedupPath('tab=split-books'));
    await expect(page.getByTestId('repairs-rail')).toBeVisible();
    await expectFinalUrl(page, reviewPath('lane=repairs&fixer=fragment-consolidation'));
    await expect(page.getByTestId('repairs-fixer-fragment-consolidation')).toHaveClass(/Mui-selected/);
  });

  test('/dedup/labels opens the Duplicates lane on Labels', async ({ page }) => {
    await page.goto(paths.dedupLabels);
    await expect(page.getByTestId('dupes-subview-labels')).toHaveAttribute('aria-pressed', 'true');
    await expectFinalUrl(page, reviewPath('lane=dupes&view=labels'));
  });

  test('an unknown tab keeps book and drops every other param', async ({ page }) => {
    await page.goto(dedupPath('tab=unified&book=01ABCDEFGHIJKLMNOPQRSTUV01&foo=1'));
    await expect(page.getByTestId('dupes-rail')).toBeVisible();
    await expectFinalUrl(page, reviewPath('lane=dupes&book=01ABCDEFGHIJKLMNOPQRSTUV01'));
  });

  test('Back after a redirect does not return to the redirecting URL', async ({ page }) => {
    await page.goto(reviewLanePath('metadata'));
    await page.goto(dedupPath('tab=authors'));
    await expect(page.getByTestId('authors-rail')).toBeVisible();
    await page.goBack();
    await expectFinalUrl(page, reviewLanePath('metadata'));
  });
});
