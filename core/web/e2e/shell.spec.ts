// file: core/web/e2e/shell.spec.ts
// guid: d386d92f-252b-450f-9778-3b1243d92c3d

// shell.spec.ts (07 §7.18): first-run setup and sign-in, the module's page in
// the one sidebar, and what the shell does when the server's module list says
// something else than the bundle: a module of another major version is hidden,
// another core version blocks the page, a module disabled by an operator is
// gone after the restart, and a server that went back to a build without the
// shell shows the reload banner.
//
// One hello binary has one version of everything, so the three mismatch tests
// change the real /modules answer on its way to the page. The disabled-module
// test changes nothing: it stores the setting and restarts the server.

import { expect, type Page, test } from '@playwright/test';
import { ADMIN, Hello, moduleNav, send, signIn } from './hello';

const MODULES = '**/api/core/v1/modules';

interface ModulesDoc {
  core: { version: string };
  app: { ui_build_id: string };
  modules: { id: string; version: string }[];
}

/** Rewrites the server's module list before the page reads it. */
async function rewriteModules(page: Page, change: (doc: ModulesDoc) => void): Promise<void> {
  await page.route(MODULES, async (route) => {
    const response = await route.fetch();
    if (!response.ok()) return route.fulfill({ response });
    const json = (await response.json()) as ModulesDoc;
    change(json);
    await route.fulfill({ response, json });
  });
}

test.describe('first run', () => {
  let hello: Hello;
  test.beforeAll(async () => {
    hello = await Hello.start();
  });
  test.afterAll(async () => {
    await hello?.dispose();
  });

  test('the first administrator is created at /setup and is signed in', async ({ page }) => {
    await page.goto(`${hello.url}/`);
    await expect(page).toHaveURL(/\/setup/);
    await page.getByLabel('Bootstrap token').fill(hello.bootstrapToken());
    await page.getByRole('button', { name: 'Continue' }).click();
    await page.getByLabel('Username').fill(ADMIN.username);
    await page.getByLabel('Password', { exact: false }).first().fill(ADMIN.password);
    await page.getByLabel('Confirm password').fill(ADMIN.password);
    await page.getByRole('button', { name: 'Create account' }).click();
    await expect(page.getByRole('heading', { name: 'Hello' })).toBeVisible();
    await expect(moduleNav(page)).toBeVisible();
  });
});

test.describe('signed in', () => {
  let hello: Hello;
  test.beforeAll(async ({ playwright }) => {
    hello = await Hello.start();
    const request = await playwright.request.newContext();
    await hello.createAdmin(request);
    await request.dispose();
  });
  test.afterAll(async () => {
    await hello?.dispose();
  });

  /** Signs in and waits for the home page. */
  async function home(page: Page): Promise<void> {
    await page.goto(`${hello.url}/login`);
    await signIn(page);
    await expect(page).toHaveURL(`${hello.url}/`);
  }

  test('a wrong password stays on /login with a message, the right one returns to the page asked for', async ({ page }) => {
    await page.goto(`${hello.url}/hello/greeting`);
    await expect(page).toHaveURL(/\/login\?return=/);
    await page.getByLabel('Username or email').fill(ADMIN.username);
    await page.getByLabel('Password').fill('i-am-the-joker');
    await page.getByRole('button', { name: 'Sign in' }).click();
    await expect(page.getByRole('alert')).toBeVisible();
    await expect(page).toHaveURL(/\/login\?return=/);
    await signIn(page);
    await expect(page).toHaveURL(`${hello.url}/hello/greeting`);
    await expect(page.getByRole('heading', { name: 'Greeting' })).toBeVisible();
  });

  test('the sidebar holds the shell entries and the module entry, and the module page calls its API', async ({ page }) => {
    await home(page);
    for (const entry of ['Home', 'Activity', 'Settings', 'System', 'Users', 'Hello']) {
      await expect(page.getByRole('navigation').getByText(entry, { exact: true })).toBeVisible();
    }
    await moduleNav(page).click();
    await expect(page).toHaveURL(`${hello.url}/hello/greeting`);
    await page.getByLabel('Name').fill('Robin');
    await page.getByRole('button', { name: 'Greet' }).click();
    await expect(page.getByTestId('greeting')).toContainText('Robin');
  });

  test('a module whose server version is incompatible is hidden, and System says why', async ({ page }) => {
    await rewriteModules(page, (doc) => {
      for (const m of doc.modules) if (m.id === 'hello') m.version = '2.0.0';
    });
    await home(page);
    await page.getByRole('navigation').getByText('System', { exact: true }).click();
    await expect(page.getByTestId('ui-diagnostics')).toContainText('version-incompatible · hello');
    await expect(moduleNav(page)).toHaveCount(0);
    await page.goto(`${hello.url}/hello/greeting`);
    await expect(page.getByRole('heading', { name: 'Not found' })).toBeVisible();
  });

  test('another core version blocks the page', async ({ page }) => {
    await rewriteModules(page, (doc) => {
      doc.core.version = '99.0.0';
    });
    await page.goto(`${hello.url}/login`);
    await signIn(page);
    await expect(page.getByText('UI and server versions do not match')).toBeVisible();
    await expect(page.getByText(/the server runs core 99\.0\.0/)).toBeVisible();
    await expect(page.getByRole('navigation')).toHaveCount(0);
  });

  // The half of the stale-build rule only a signed-in shell can see: the module
  // list of a server that serves no shell bundle. A changed X-App-Build is
  // stale-build.spec.ts.
  test('a server without a shell bundle behind this page shows the reload banner', async ({ page }) => {
    await rewriteModules(page, (doc) => {
      doc.app.ui_build_id = '';
    });
    await home(page);
    const banner = page.getByTestId('stale-build-banner');
    await expect(banner).toBeVisible();
    await expect(banner).toHaveAttribute('data-reason', 'legacy-spa');
    await expect(banner.getByRole('button', { name: 'Reload' })).toBeVisible();
  });

  // Last: it leaves the module disabled.
  test('a module disabled in the settings is gone after the restart', async ({ page }) => {
    await home(page);
    await expect(moduleNav(page)).toBeVisible();
    const res = await send(page, 'PATCH', '/api/core/v1/settings', { set: { 'core.modules.hello.enabled': false } });
    expect(res.status, JSON.stringify(res.body)).toBe(200);
    await hello.restart();

    await page.goto(`${hello.url}/`);
    await expect(page.getByRole('navigation').getByText('Home', { exact: true })).toBeVisible();
    // The module list has arrived once System can say the module is off.
    await page.getByRole('navigation').getByText('System', { exact: true }).click();
    await expect(page.getByTestId('ui-diagnostics')).toContainText('module-not-enabled · hello');
    await expect(moduleNav(page)).toHaveCount(0);
    await page.goto(`${hello.url}/hello/greeting`);
    await expect(page.getByRole('heading', { name: 'Not found' })).toBeVisible();
    expect((await page.request.get(`${hello.url}/api/hello/v1/greeting?name=Robin`)).status()).toBe(404);
  });
});
