// file: core/web/e2e/tabs.spec.ts
// guid: 50b5db21-2fcd-44b6-9be4-c68eb3374f0f

// tabs.spec.ts (07 §7.18, FE-9, FE2-2): six tabs of one app over plain
// HTTP/1.1 on an address that is not loopback. A browser opens at most six
// connections to such a server, so six event streams would leave none for the
// pages; and the page is not a secure context, so there are no Web Locks and
// the tabs must elect the one that holds the stream by heartbeat.

import { expect, type Page, test } from '@playwright/test';
import { Hello, lanAddress, moduleNav, send, signIn } from './hello';

const TABS = 6;
const EVENTS = '/api/core/v1/events';
const TASK_TOPIC = 'core.task.run-changed.v1';

let hello: Hello;
test.beforeAll(async ({ playwright }) => {
  hello = await Hello.start({ host: lanAddress() });
  const request = await playwright.request.newContext();
  await hello.createAdmin(request);
  await request.dispose();
});
test.afterAll(async () => {
  await hello?.dispose();
});

type Spied = Window & { __events: { id?: string; topic: string }[] };

/** Records every event the tabs share, in each tab, from before the app starts. */
function spyOnChannel(): void {
  const w = window as unknown as Spied;
  w.__events = [];
  new BroadcastChannel('hello.realtime').onmessage = (e: MessageEvent<{ t?: string; id?: string; event?: { topic: string } }>) => {
    if (e.data?.t === 'event' && e.data.event) w.__events.push({ id: e.data.id, topic: e.data.event.topic });
  };
}

test('six tabs load and share one event stream, which another tab takes over', async ({ context }) => {
  test.setTimeout(120_000);
  await context.addInitScript(spyOnChannel);

  // The streams that are open now, and how often each tab read the module list.
  const open = new Map<Page, number>();
  const modulesReads = new Map<Page, number>();
  const bump = (m: Map<Page, number>, p: Page, by: number) => m.set(p, (m.get(p) ?? 0) + by);
  const path = (url: string) => new URL(url).pathname;
  const newTab = async () => {
    const page = await context.newPage();
    page.on('request', (r) => {
      if (path(r.url()) === EVENTS) bump(open, page, 1);
      if (path(r.url()) === '/api/core/v1/modules') bump(modulesReads, page, 1);
    });
    for (const end of ['requestfinished', 'requestfailed'] as const) {
      page.on(end, (r) => {
        if (path(r.url()) === EVENTS) bump(open, page, -1);
      });
    }
    page.on('close', () => open.delete(page));
    return page;
  };
  const holders = () => [...open].filter(([, n]) => n > 0).map(([p]) => p);
  const streams = () => [...open.values()].reduce((a, b) => a + b, 0);

  const first = await newTab();
  await first.goto(`${hello.url}/login`);
  await signIn(first);
  await expect(moduleNav(first)).toBeVisible();
  expect(await first.evaluate(() => ({ secure: window.isSecureContext, locks: 'locks' in navigator }))).toEqual({ secure: false, locks: false });

  const tabs = [first];
  while (tabs.length < TABS) {
    const tab = await newTab();
    await tab.goto(`${hello.url}/hello/greeting`);
    // The page's own chunk, the module list and an API call all got a connection.
    await expect(tab.getByRole('heading', { name: 'Greeting' })).toBeVisible();
    await expect(moduleNav(tab)).toBeVisible();
    tabs.push(tab);
  }
  await expect.poll(streams, { message: 'one stream for six tabs' }).toBe(1);

  /** Starts a run in one tab and checks that every tab hears of it, each event once. */
  const everyTabHears = async (from: Page, among: Page[]) => {
    for (const t of among) await t.evaluate(() => ((window as unknown as Spied).__events = []));
    const res = await send(from, 'POST', '/api/core/v1/tasks/definitions/hello.count/runs', {});
    expect(res.status, JSON.stringify(res.body)).toBeLessThan(300);
    for (const t of among) {
      await expect.poll(() => t.evaluate((topic) => (window as unknown as Spied).__events.filter((e) => e.topic === topic).length, TASK_TOPIC)).toBeGreaterThan(0);
      const ids = await t.evaluate(() => (window as unknown as Spied).__events.map((e) => e.id));
      expect(new Set(ids).size, `each event once in ${ids}`).toBe(ids.length);
    }
  };
  await everyTabHears(tabs[TABS - 1], tabs);

  // The tab that holds the stream closes: another one opens it.
  const [leader] = holders();
  await leader.close();
  const rest = tabs.filter((t) => t !== leader);
  await expect.poll(streams, { message: 'one stream after the holder closed', timeout: 20_000 }).toBe(1);
  await everyTabHears(rest[0], rest);

  // The server goes away and comes back: every tab says so, and the stream's
  // reset reaches the app in every tab, which reads the module list again.
  const before = new Map(modulesReads);
  await hello.down();
  for (const t of rest) await expect(t.getByText('Connection lost')).toBeVisible();
  await hello.up();
  for (const t of rest) {
    await expect.poll(() => modulesReads.get(t) ?? 0, { message: 'the module list is read again', timeout: 30_000 }).toBeGreaterThan(before.get(t) ?? 0);
    await expect(t.getByText('Connection lost')).toHaveCount(0);
  }
  await expect.poll(streams).toBe(1);
});
