// file: core/web/e2e/two-apps.spec.ts
// guid: 5a435dc6-13bd-4c0c-a569-561e487f6a10

// two-apps.spec.ts (07 §7.18, FE-6): two servers on one host, two ports. A
// cookie belongs to the host, not the port, so the browser sends each server
// both sessions; they stay apart only because each app names its own cookie
// (<AppID>_session by default). Both servers here run the hello binary, so the
// second gets the name another app ID would give it.

import { expect, test } from '@playwright/test';
import { ADMIN, Hello, signIn } from './hello';

let first: Hello;
let second: Hello;

test.beforeAll(async ({ playwright }) => {
  [first, second] = await Promise.all([Hello.start(), Hello.start({ env: { HELLO_CORE_AUTH_SESSION_COOKIE_NAME: 'arkham_session' } })]);
  const request = await playwright.request.newContext();
  await first.createAdmin(request);
  await second.createAdmin(request);
  await request.dispose();
});
test.afterAll(async () => {
  await Promise.all([first?.dispose(), second?.dispose()]);
});

test('signing in to one app, and out of it, leaves the other signed in', async ({ page, context }) => {
  const home = page.getByRole('navigation').getByText('Home', { exact: true });

  await page.goto(`${first.url}/login`);
  await signIn(page);
  await expect(home).toBeVisible();

  // The first app's cookie reaches the second and does not count as a session there.
  await page.goto(`${second.url}/`);
  await expect(page).toHaveURL(/\/login/);
  await signIn(page);
  await expect(home).toBeVisible();
  expect((await context.cookies()).map((c) => c.name).filter((n) => n.endsWith('_session')).sort()).toEqual(['arkham_session', 'hello_session']);

  await page.goto(`${first.url}/`);
  await expect(home).toBeVisible();

  await page.getByRole('button', { name: ADMIN.username }).click();
  await page.getByRole('menuitem', { name: /sign out|log ?out/i }).click();
  await expect(page).toHaveURL(/\/login/);
  await page.goto(`${second.url}/`);
  await expect(home).toBeVisible();
});
