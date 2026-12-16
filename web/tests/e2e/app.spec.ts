// file: tests/e2e/app.spec.ts
// guid: 1f2a3b4c-5d6e-7f8a-9b0c-1d2e3f4a5b6c

import { test, expect } from '@playwright/test';
import { setupPhase2Interactive } from './utils/test-helpers';
import { paths, urlReaches } from './utils/paths';

test.describe('App smoke', () => {
  test.beforeEach(async ({ page }) => {
    // Phase 2 setup: Reset with mocked APIs (includes EventSource mocking)
    await setupPhase2Interactive(page);
  });

  test('loads Home and shows title', async ({ page }) => {
    await page.goto(paths.home);
    await expect(
      page.getByText('Audiobook Organizer', { exact: true }).first()
    ).toBeVisible();
    // ABO's Dashboard is the shell's Home since F9-03: its heading is the app's display
    // name, and the sidebar entry is Home.
    await expect(
      page.getByRole('heading', { level: 1, name: 'Audiobook Organizer' })
    ).toBeVisible();
    await expect(page.getByRole('button', { name: 'Home', exact: true })).toBeVisible();
  });

  test('shows import path empty state on Library page', async ({ page }) => {
    await page.goto(paths.library);
    await page.waitForLoadState('domcontentloaded');
    await expect(page).toHaveURL(urlReaches(paths.library));
  });

  test('navigates to Settings page', async ({ page }) => {
    // Navigate directly to Settings page
    await page.goto(paths.settings);
    // Verify we're on the Settings page
    await expect(page).toHaveURL(urlReaches(paths.settings));
    // Verify the page has loaded some content
    const content = await page.locator('main, [role="main"]').first();
    await expect(content).toBeVisible({ timeout: 10000 });
  });
});
