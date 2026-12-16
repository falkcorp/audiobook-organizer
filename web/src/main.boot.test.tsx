// file: web/src/main.boot.test.tsx
// guid: 3e9a5c17-8d24-4f60-b1a7-c5d2e0f8a936

// The booted SPA (main.tsx itself, not a test harness) has a shell app ID, so
// the shell's saved state works. Before it did, storageKey() threw inside the
// operations bell, the throw was swallowed, and the collapse state was never
// saved in the running app. Since F9-03 main.tsx is createShell(...).mount(), so
// the bell checked here is the books module's top-bar item as the real shell
// draws it, not a stand-in for the old App.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, screen, within } from '@testing-library/react';

// main.tsx creates its own React root, which neither Testing Library's cleanup nor
// emptying document.body unmounts. A root left mounted keeps work alive past the test:
// the real AuthProvider's status check retries three times a second apart after the
// stubbed fetch rejects, and when it finally calls setState the file may already be
// over and jsdom gone, so React reads window.event on a missing window ("window is not
// defined", an unhandled error that fails the run although every test passed). Every
// root main creates is recorded here and unmounted when its page "unloads".
const roots = vi.hoisted(() => [] as { unmount: () => void }[]);

vi.mock('react-dom/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('react-dom/client')>();
  const createRoot: typeof actual.createRoot = (...args) => {
    const root = actual.createRoot(...args);
    roots.push(root);
    return root;
  };
  return { ...actual, createRoot, default: { ...actual, createRoot } };
});

/** What a page unload does to the booted app: unmount its root, so its effects clean up. */
function unloadPage() {
  act(() => {
    for (const root of roots.splice(0)) root.unmount();
  });
}

const KEY = 'abo.operations.indicatorCollapse';
const done = { id: 'c1', type: 'scan', status: 'completed', progress: 1, total: 1, message: '' };

function urlOf(input: RequestInfo | URL): string {
  if (typeof input === 'string') return input;
  return input instanceof URL ? input.href : input.url;
}

function json(body: unknown): Response {
  return new Response(JSON.stringify(body), { status: 200, headers: { 'Content-Type': 'application/json' } });
}

/**
 * The server, as far as the shell needs one to draw its layout: auth is disabled (so
 * the shell signs nobody in and asks for no /me), /modules mounts the books module
 * under ABO's app ID, and books' setup is done. Everything else fails, as a server
 * that is not there would.
 */
async function serverFetch(input: RequestInfo | URL): Promise<Response> {
  const path = new URL(urlOf(input), 'http://localhost').pathname;
  if (path === '/api/core/v1/auth/status') return json({ setup_required: false, auth_disabled: true });
  if (path === '/api/core/v1/modules') {
    const { serverModulesFor } = await import('@mediacore/shell/testing');
    const { booksModule } = await import('./modules/books/module');
    return json(serverModulesFor('abo', [booksModule]));
  }
  if (path === '/api/v1/config') return json({ root_dir: '/library', setup_complete: true });
  throw new Error('no network in this test');
}

/** Loads the page: main.tsx mounts the real shell, which draws the books module's bell in its top bar. */
async function boot() {
  unloadPage(); // a fresh page load replaces the previous page's React root
  vi.resetModules();
  document.body.innerHTML = '<div id="root"></div>';
  await import('./main');
  // The bell is a lazy top-bar item, drawn once auth and /modules have answered.
  await screen.findByTestId('operations-bell', {}, { timeout: 5000 });
  // vi.resetModules gave main a fresh store module too; seed the one it renders from.
  const { useOperationsStore: store } = await import('./stores/useOperationsStore');
  await act(async () => {
    store.setState({
      operations: { c1: done as never },
      activeOperations: [],
      alertOperations: [done as never],
      groupedOperations: [done as never],
      loadError: null,
    });
  });
}

beforeEach(() => {
  localStorage.clear();
  vi.stubGlobal('fetch', vi.fn(serverFetch));
});
afterEach(() => {
  unloadPage();
  vi.unstubAllGlobals();
  document.body.innerHTML = '';
});

describe('main.tsx boot', () => {
  it('sets the shell app ID before the first render', async () => {
    await boot();
    const { storageKey: key } = await import('@mediacore/shell');
    expect(key('operations', 'indicatorCollapse')).toBe(KEY);
  });

  it('persists the bell collapse toggle across a remount', async () => {
    const toggleCompleted = () => {
      fireEvent.click(screen.getByTestId('operations-bell'));
      fireEvent.click(within(screen.getByRole('presentation')).getByText(/^Completed/));
    };
    const saved = () => JSON.parse(localStorage.getItem(KEY) ?? 'null');

    await boot();
    toggleCompleted(); // Completed starts collapsed, so this opens it
    expect(saved()).toMatchObject({ completed: true });

    await boot(); // a fresh page load: the state is read back, not reset to the default
    toggleCompleted(); // so this closes it again
    expect(saved()).toMatchObject({ completed: false });
  });
});
