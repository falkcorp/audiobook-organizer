// file: web/tests/e2e/itunes-bidirectional-sync.spec.ts
// guid: f1e2a3b4-c5d6-7890-fghi-j1k2l3m4n5o6

import { test, expect } from '@playwright/test';
import { setupMockApi } from './utils/test-helpers';
import { settingsPath } from './utils/paths';
import { settingsPanelLink } from './utils/settingsPanels';

test('An old iTunes bookmark opens the settings chooser without requesting a sync', async ({ page }) => {
  await setupMockApi(page);
  const requests: string[] = [];
  page.on('request', (req) => {
    if (new URL(req.url()).pathname.includes('/api/v1/itunes/')) requests.push(req.url());
  });
  await page.goto(settingsPath('itunes'));
  await expect(page.getByText('Choose a panel.', { exact: true })).toBeVisible();
  await expect(settingsPanelLink(page, 'library')).toBeVisible();
  expect(requests).toEqual([]);
});
