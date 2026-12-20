// file: web/tests/e2e/itunes-import.spec.ts
// guid: 8d0eb913-029f-42f1-ad7b-984aa66a6fdc

import { test, expect } from '@playwright/test';
import { setupMockApi } from './utils/test-helpers';
import { paths } from './utils/paths';
import { settingsPanelLink } from './utils/settingsPanels';

test('Settings omits the iTunes import link', async ({ page }) => {
  await setupMockApi(page);
  await page.goto(paths.settings);
  await expect(settingsPanelLink(page, 'library')).toBeVisible();
  await expect(settingsPanelLink(page, 'itunes')).toHaveCount(0);
});
