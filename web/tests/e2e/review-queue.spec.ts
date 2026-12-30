// file: web/tests/e2e/review-queue.spec.ts
// guid: 64912631-8063-4be3-9cd9-0e3f74182d72
//
// The one review queue, on a desktop and a phone: it is what Review opens on, each
// section leads to its full list and back, and no list has a tab of its own.

import { expect, test, type Page } from '@playwright/test';
import { paths, phonePaths } from './utils/paths';
import { generateTestBooks, setupMockApi } from './utils/test-helpers';

async function openWithQueue(page: Page, path: string) {
  await setupMockApi(page, { books: generateTestBooks(5) });
  const section = (id: string, actionable: number) => ({ id, state: 'ok', actionable });
  const bare = (body: unknown) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
  const json = (data: unknown) => bare({ data });
  await page.route('**/api/v1/review/summary*', (r) =>
    r.fulfill(
      json({
        generated_at: '2026-12-30T00:00:00Z',
        total_actionable: 3,
        sections: [section('metadata', 2), section('regroup', 1), section('authors', 0)],
      })
    )
  );
  const match = (id: string) => ({
    status: 'matched',
    candidate_hash: `h-${id}`,
    book: { id, title: `Old name ${id}`, author: 'Author A', file_path: `/lib/${id}`, duration_seconds: 36000 },
    candidate: { title: `Real name ${id}`, author: 'Author A', source: 'audible', asin: 'B000000001', score: 0.97, duration_sec: 36000 },
  });
  await page.route('**/api/v1/audiobooks/metadata/cache/review?*', (r) =>
    r.fulfill(json({ results: [match('m1'), match('m2')], total_count: 2, generation: 'g', facets: {} }))
  );
  const group = {
    id: 'g1',
    kind: 'regroup.multidisc',
    folder_ref: '/lib/Dune',
    status: 'pending',
    summary: 'Dune',
    payload: JSON.stringify({ recommendedAction: 'combine', recommendationReason: 'Two discs of one book.' }),
    created_at: '2026-12-29T00:00:00Z',
    updated_at: '2026-12-29T00:00:00Z',
  };
  await page.route('**/api/v1/review/items*', (r) =>
    r.fulfill(bare({ items: [group], count: 1, total: 1, limit: 5, offset: 0 }))
  );
  await page.goto(path);
}

test('desktop: Review is the queue, and every full list is one step away and back', async ({ page }) => {
  await openWithQueue(page, paths.review);
  await expect(page.getByTestId('inbox-section-metadata')).toContainText('Real name m1');
  await expect(page.getByTestId('regroup-card-g1')).toBeVisible();
  await expect(page.getByTestId('review-workspace').getByRole('tab')).toHaveCount(0);

  await page.getByTestId('inbox-section-regroup').getByRole('link', { name: 'Full view' }).click();
  await expect(page.getByTestId('regroup-rail')).toBeVisible();
  await expect(page.getByTestId('lane-menu')).toHaveText('Folder groups');
  await page.getByTestId('review-back').click();
  await expect(page.getByTestId('inbox-section-regroup')).toBeInViewport();

  // A list with nothing waiting has no section, so only the menu leads to it.
  await expect(page.getByTestId('inbox-section-authors')).toHaveCount(0);
  await page.getByTestId('lane-menu').click();
  await page.getByTestId('lane-item-authors').click();
  await expect(page.getByTestId('authors-panel')).toBeVisible();
});

test.describe('phone', () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true });

  test('Review holds the match list, and the old Apply address leads there', async ({ page }) => {
    await openWithQueue(page, phonePaths.review);
    await expect(page.getByTestId('inbox-section-metadata')).toContainText('Real name m1');
    await expect(page.locator('.MuiBottomNavigation-root button')).toHaveCount(3);

    await page.getByTestId('inbox-section-metadata').getByRole('link', { name: 'Full view' }).click();
    await expect(page.getByRole('heading', { name: 'Metadata matches' })).toBeVisible();
    await expect(page.getByText('Real name m1').first()).toBeVisible();
    await page.getByRole('button', { name: 'Back', exact: true }).click();
    await expect(page.getByTestId('inbox-section-metadata')).toBeVisible();

    await page.goto(phonePaths.oldApply);
    await expect.poll(() => new URL(page.url()).pathname).toBe(phonePaths.matches);
  });
});
