// file: web/tests/e2e/utils/mockModules.ts
// guid: 659c50b7-362c-4c28-91b7-afe2f211881a

// The shell's module list (GET /api/core/v1/modules, F9-03). Every page the shell
// renders waits on it: without it a module page shows "The module list did not
// load". The real server answers it only to a signed-in caller, so every spec
// mocks it: setupMockApiRoutes and installCoreAuthMock answer it in their own
// route handlers, and a spec that mocks by patching window.fetch (its shim falls
// through to the network for anything it does not know) calls mockShellModules.

import type { Page } from '@playwright/test';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { manifest as booksManifest } from '../../../src/modules/books/manifest.gen';
import { SHELL_APP_ID } from '../../../src/shellAppId';

/**
 * The /api/core/v1/modules document for the books module, built from the generated
 * manifest the server declares and the shell package's version (the shell refuses a
 * server whose core version is not compatible with its own).
 */
export function mockServerModules() {
  const shellPkg = JSON.parse(
    readFileSync(
      fileURLToPath(new URL('../../../node_modules/@mediacore/shell/package.json', import.meta.url)),
      'utf8'
    )
  ) as { version: string };
  const m = booksManifest;
  return {
    core: { version: shellPkg.version },
    app: { id: SHELL_APP_ID, display_name: 'Audiobook Organizer', version: '0.0.0', ui_build_id: '' },
    restart_required: false,
    modules: [
      {
        id: m.id,
        version: m.version,
        display_name: m.displayName,
        ui: {
          pages: [...m.pages],
          nav: [...m.nav],
          settings_panels: [...m.settingsPanels],
          widgets: [...m.widgets],
          banners: [...m.banners],
          top_bar_items: [...m.topBarItems],
          user_page: [...m.userPage],
          activity_panes: [...m.activityPanes],
          setup_steps: [...m.setupSteps],
        },
      },
    ],
  };
}

/** Answers GET /api/core/v1/modules with mockServerModules(). Call before the first page.goto. */
export async function mockShellModules(page: Page): Promise<void> {
  await page.route('**/api/core/v1/modules', (route) =>
    route.request().method() === 'GET'
      ? route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(mockServerModules()) })
      : route.fallback()
  );
}
