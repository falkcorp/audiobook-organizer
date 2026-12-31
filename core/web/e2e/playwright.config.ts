// file: core/web/e2e/playwright.config.ts
// guid: 6d2f9a14-8b53-4e70-a1c6-0e7b3d5f9c28

// The shell's Playwright suite against the hello example built with
// -tags embed_frontend (07 §7.3.1, §7.18): `make -C core e2e` builds
// core/bin/hello and runs this. The shared server below serves the anonymous
// checks (bundle, stale-build) on the default port, :8484; a spec that signs
// in or restarts starts its own (hello.ts).

import { mkdtempSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { defineConfig, devices } from '@playwright/test';

const state = mkdtempSync(join(tmpdir(), 'hello-e2e-'));
const BASE = process.env.HELLO_E2E_URL ?? 'http://localhost:8484';

export default defineConfig({
  testDir: '.',
  testMatch: '*.spec.ts',
  fullyParallel: false,
  workers: 1,
  retries: 0,
  reporter: [['list']],
  use: { baseURL: BASE, trace: 'retain-on-failure' },
  projects: [
    { name: 'chromium', use: { ...devices['Desktop Chrome'] } },
    // The chunk and header checks are the server's and the build's, the same in every browser.
    { name: 'webkit', use: { ...devices['Desktop Safari'] }, testMatch: ['shell.spec.ts', 'tabs.spec.ts', 'two-apps.spec.ts'] },
  ],
  webServer: process.env.HELLO_E2E_URL
    ? undefined
    : {
        command: join(import.meta.dirname, '../../bin/hello'),
        url: `${BASE}/livez`,
        reuseExistingServer: false,
        timeout: 60_000,
        env: { HELLO_CORE_PATHS_STATE_DIR: state, HELLO_CORE_STORAGE_PATH: join(state, 'db') },
        stdout: 'pipe',
        stderr: 'pipe',
      },
});
