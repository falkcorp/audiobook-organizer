// file: web/tests/e2e/scan-import-organize.spec.ts
// guid: 6a7b8c9d-0e1f-2a3b-4c5d-6e7f8a9b0c1d

import { test, expect, type Page } from '@playwright/test';
import {
  generateTestBooks,
  mockEventSource,
  skipWelcomeWizard,
  setupLibraryWithBooks,
  waitForToast,
  waitForTagPanel,
} from './utils/test-helpers';
import { libraryPath, paths, settingsPath } from './utils/paths';
import { BOOKS_PERMISSIONS } from '../../src/generated/permissions';
import { mockShellModules } from './utils/mockModules';

type ScanMockOptions = {
  scanBooks: Array<Record<string, unknown>>;
  scanError?: boolean;
  scanErrors?: string[];
};

const setupScanWorkflow = async (page: Page, options: ScanMockOptions) => {
  // The fetch shim below falls through to the network for the shell's module list.
  await mockShellModules(page);
  await page.addInitScript(({ scanBooks, scanError, scanErrors, permissions }) => {
    // Persist state across page navigations using sessionStorage
    const STORAGE_KEY = '__scanWorkflowState';
    const savedState = sessionStorage.getItem(STORAGE_KEY);
    let state: { importPaths: Array<Record<string, unknown>>; libraryBooks: Array<Record<string, unknown>> };
    if (savedState) {
      state = JSON.parse(savedState);
    } else {
      state = {
        importPaths: [],
        libraryBooks: [...scanBooks],
      };
    }
    let importPaths = state.importPaths;
    let libraryBooks = state.libraryBooks;
    const scanErrorList = Array.isArray(scanErrors) ? scanErrors : [];

    const saveState = () => {
      sessionStorage.setItem(STORAGE_KEY, JSON.stringify({ importPaths, libraryBooks }));
    };

    // Adds the { data: ... } envelope the real API returns. This spec mocks by
    // patching window.fetch rather than using page.route + setupMockApi, so it
    // gets none of the shared handlers and needs its own copy.
    //
    // Additive: `{ ...body, data: body }` keeps every top-level key, so readers
    // using `body.items` and readers using `body.data.items` both work. Arrays
    // and already-wrapped bodies are left alone.
    const jsonResponse = (body: unknown, status = 200) => {
      const envelope =
        body && typeof body === 'object' && !Array.isArray(body) && !('data' in body)
          ? { ...(body as Record<string, unknown>), data: body }
          : body;
      return new Response(JSON.stringify(envelope), {
        status,
        headers: { 'Content-Type': 'application/json' },
      });
    };

    const originalFetch = window.fetch.bind(window);
    const shim = (input: RequestInfo | URL, init?: RequestInit) => {
      const url =
        typeof input === 'string'
          ? input
          : input instanceof URL
            ? input.toString()
            : input.url;
      const method = (init?.method || 'GET').toUpperCase();
      const urlObj = new URL(url, window.location.origin);
      const pathname = urlObj.pathname;
      const body = typeof init?.body === 'string' ? init.body : '';
      const payload = body ? JSON.parse(body) : {};

      // Auth first. Without it the shim falls through to the real server, the
      // auth check fails, and every page renders the LOGIN screen — which is
      // why these tests timed out looking for buttons that were never going to
      // be there. api.getAuthStatus() reads body.data, so the envelope matters.
      //
      // Signed in as an admin, with authentication on: adding an import path is one of
      // the actions core refuses under auth-off (SEC5-8), so the SPA disables the Add
      // Path button for an anonymous caller.
      if (pathname === '/api/core/v1/auth/status') {
        return Promise.resolve(
          jsonResponse({ has_users: true, auth_disabled: false, setup_required: false })
        );
      }
      if (pathname === '/api/core/v1/me') {
        const stamp = '2026-11-27T00:00:00Z';
        return Promise.resolve(
          jsonResponse({
            user: {
              id: 'user-admin',
              username: 'admin',
              email: 'admin@example.test',
              roles: ['admin'],
              status: 'active',
              created_at: stamp,
              updated_at: stamp,
              email_verified: false,
              has_password: true,
              password_reset_required: false,
              sign_in_restricted: false,
            },
            permissions,
            method: 'session',
            owner_verified: false,
          })
        );
      }

      if (pathname === '/api/v1/import-paths' && method === 'GET') {
        return Promise.resolve(jsonResponse({ import_paths: importPaths }));
      }
      if (pathname === '/api/v1/import-paths' && method === 'POST') {
        const newPath = {
          id: importPaths.length + 1,
          path: payload.path,
          name: payload.name,
          enabled: true,
          created_at: new Date().toISOString(),
          book_count: 0,
        };
        importPaths = [...importPaths, newPath];
        saveState();
        return Promise.resolve(jsonResponse({ import_path: newPath }));
      }
      if (
        pathname.startsWith('/api/v1/import-paths/') &&
        method === 'DELETE'
      ) {
        const id = Number(pathname.split('/').pop() || 0);
        importPaths = importPaths.filter((p) => p.id !== id);
        saveState();
        return Promise.resolve(jsonResponse({}));
      }
      // Starting an operation. The app posts to core's
      // /api/core/v1/tasks/definitions/{kind}/runs, so the two starters below
      // are keyed by kind and the answer is core's {id, kind}.
      const runScan = () => {
        libraryBooks = libraryBooks.map((book) => ({
          ...book,
          library_state: 'imported',
        }));
        saveState();
        return {
          id: 'scan-op-1',
          type: 'scan',
          status: 'running',
          progress: 0,
          total: libraryBooks.length,
          message: 'Scanning',
          created_at: new Date().toISOString(),
          errors: scanErrorList,
        };
      };
      // `unknown[]`, not `string[]`: the books in this shim are loosely typed,
      // so `book.id` is unknown and a stricter signature does not compile.
      const runOrganize = (ids: unknown[]) => {
        libraryBooks = libraryBooks.map((book) =>
          ids.includes(book.id)
            ? { ...book, library_state: 'organized' }
            : book
        );
        saveState();
        return {
          id: 'organize-op-1',
          type: 'organize',
          status: 'running',
          progress: 0,
          total: ids.length,
          message: 'Organizing',
          created_at: new Date().toISOString(),
        };
      };

      const started = pathname.match(/^\/api\/core\/v1\/tasks\/definitions\/([^/]+)\/runs$/);
      if (started && method === 'POST') {
        const kind = decodeURIComponent(started[1]);
        const coreJson = (b: unknown, status: number) =>
          new Response(JSON.stringify(b), { status, headers: { 'Content-Type': 'application/json' } });
        if (kind === 'books.library.scan' || kind === 'books.library.scan-full') {
          if (scanError) {
            return Promise.resolve(
              new Response(JSON.stringify({ status: 500, title: 'Scan failed', detail: 'Scan failed' }), {
                status: 500,
                headers: { 'Content-Type': 'application/problem+json' },
              })
            );
          }
          return Promise.resolve(coreJson({ id: runScan().id, kind }, 202));
        }
        if (kind === 'books.library.organize') {
          const ids = Array.isArray(payload.params?.book_ids)
            ? payload.params.book_ids
            : [];
          return Promise.resolve(coreJson({ id: runOrganize(ids).id, kind }, 202));
        }
        return Promise.resolve(coreJson({ id: `op-${kind}-1`, kind }, 202));
      }

      // GET /tasks/runs/:id and /tasks/runs/:id/log. These flows only ever
      // poll to completion, so the canned reply is a succeeded run.
      const run = pathname.match(/^\/api\/core\/v1\/tasks\/runs\/([^/]+)(\/log)?$/);
      if (run && method === 'GET') {
        const opId = decodeURIComponent(run[1]);
        const coreJson = (b: unknown) =>
          new Response(JSON.stringify(b), { status: 200, headers: { 'Content-Type': 'application/json' } });
        if (run[2]) {
          // The scanner writes each failed file as a warn line whose fields
          // carry file_path and reason; the Paths tab reads them back into
          // 'View Errors' once the operation is terminal.
          const lines = opId.startsWith('scan')
            ? scanErrorList.map((reason) => ({
                at: new Date().toISOString(),
                level: 'warn',
                message: 'scan: file failed',
                fields: { file_path: '/test/corrupt/book2.m4b', stage: 'read', reason },
              }))
            : [];
          return Promise.resolve(coreJson({ lines }));
        }
        const now = new Date().toISOString();
        return Promise.resolve(
          coreJson({
            id: opId,
            kind: opId.startsWith('scan') ? 'books.library.scan' : 'books.library.organize',
            mode: 'live',
            state: 'succeeded',
            held: false,
            actor: {},
            trigger: 'manual',
            created: now,
            finished: now,
            done: libraryBooks.length,
            total: libraryBooks.length,
            current: 'Complete',
          })
        );
      }
      if (pathname === '/api/v1/audiobooks/count' && method === 'GET') {
        return Promise.resolve(jsonResponse({ count: libraryBooks.length }));
      }
      if (pathname === '/api/v1/audiobooks/search' && method === 'GET') {
        const query = urlObj.searchParams.get('q') || '';
        const filtered = libraryBooks.filter((book) =>
          String(book.title || '')
            .toLowerCase()
            .includes(query.toLowerCase())
        );
        return Promise.resolve(
          jsonResponse({ items: filtered, audiobooks: filtered })
        );
      }
      // Facets. Same two shapes and the same reasoning as the shared mock in
      // utils/test-helpers.ts (see the comment there): this spec mocks via a
      // window.fetch override and inherits none of setupMockApiRoutes, so without
      // a handler the request falls through to the real server and 401s at a time
      // the test does not control, and the Browse-by-Tag panel it feeds mounts
      // mid-click and shifts Select All (PR #4105 run 39606817582).
      if (pathname === '/api/v1/audiobooks/facets' && method === 'GET') {
        if (!urlObj.searchParams.get('scoped')) {
          return Promise.resolve(jsonResponse({ genres: [], languages: [] }));
        }
        const state = (urlObj.searchParams.get('library_state') || '').toLowerCase();
        const rows = libraryBooks.filter(
          (b) => !state || String(b.library_state ?? '').toLowerCase() === state
        );
        return Promise.resolve(
          jsonResponse({ scoped_tags: [], scoped_total: rows.length })
        );
      }
      if (pathname === '/api/v1/audiobooks' && method === 'GET') {
        // Honour library_state. This handler used to return every book
        // regardless, so filtering to "Imported" after an organize still
        // listed the books the organize had just moved to 'organized' — the
        // filter looked broken when it was the mock ignoring it. The shared
        // setupMockApi has done this since it was taught query params; this
        // spec mocks via a window.fetch override and inherits none of that.
        const state = urlObj.searchParams.get('library_state');
        const rows = state
          ? libraryBooks.filter((b) => b.library_state === state)
          : libraryBooks;
        return Promise.resolve(jsonResponse({ items: rows, audiobooks: rows, count: rows.length }));
      }
      if (pathname === '/api/v1/system/status') {
        return Promise.resolve(
          jsonResponse({
            status: 'ok',
            library: {
              book_count: libraryBooks.length,
              folder_count: importPaths.length,
              total_size: 0,
            },
            import_paths: {
              book_count: libraryBooks.length,
              folder_count: importPaths.length,
              total_size: 0,
            },
            memory: {},
            runtime: {},
            operations: { recent: [] },
          })
        );
      }
      if (pathname === '/api/v1/operations/active' && method === 'GET') {
        return Promise.resolve(jsonResponse({ operations: [] }));
      }
      if (/^\/api\/core\/v1\/tasks\/runs\/[^/]+\/cancel$/.test(pathname) && method === 'POST') {
        return Promise.resolve(jsonResponse({ message: 'Cancelled' }));
      }
      if (pathname === '/api/v1/config' && method === 'GET') {
        return Promise.resolve(jsonResponse({
          data: {
            generation: 1,
            keys: [
              { name: 'root_dir', class: 'i', value: '/library' },
              { name: 'database_path', class: 'k', value: '/data/library.db' },
              { name: 'setup_complete', class: 'k', value: true },
            ],
          },
        }));
      }
      if (pathname === '/api/v1/config' && method === 'PUT') {
        return Promise.resolve(jsonResponse({
          data: {
            generation: 2,
            keys: [
              { name: 'root_dir', class: 'i', value: '/library' },
              { name: 'setup_complete', class: 'k', value: true },
            ],
            applied: [],
          },
        }));
      }
      if (pathname === '/api/v1/audiobooks/soft-deleted' && method === 'GET') {
        return Promise.resolve(jsonResponse({ items: [], count: 0, total: 0, offset: 0, limit: 100 }));
      }
      // Core's library browse route (F7-09): no registered roots in this fixture.
      if (pathname === '/api/core/v1/library/browse') {
        return Promise.resolve(jsonResponse({ roots: [] }));
      }
      // Core's integration instance lists (F7-09): none stored.
      if (/^\/api\/core\/v1\/integrations\/[a-z]+\/instances$/.test(pathname) && method === 'GET') {
        return Promise.resolve(jsonResponse({ items: [] }));
      }

      return originalFetch(input, init);
    };
    // The core client (services/coreTasks) calls fetch with a Request and no
    // init, so its method and body are read off the Request.
    window.fetch = async (input: RequestInfo | URL, init?: RequestInit) => {
      if (input instanceof Request && !init) {
        const text = await input.clone().text();
        return shim(input, { method: input.method, ...(text ? { body: text } : {}) });
      }
      return shim(input, init);
    };
  }, { ...options, permissions: Object.values(BOOKS_PERMISSIONS) });
};


// NOTE: navigate to settingsPath('paths') (/settings/books.paths), not '/settings'.
//
// "Add Import Path" is rendered only by the books Paths panel
// (components/settings/PathsSettingsTab.tsx). The shell's bare /settings shows
// the panel list and no panel, so the button never appears and the click times
// out; /settings/books.paths is the panel's own address since F9-03.
test.describe('Scan/Import/Organize Workflow', () => {
  // Setup handled per-test by setupScanWorkflow() or setupLibraryWithBooks()
  // setupLibraryWithBooks() calls setupMockApi() which includes skipWelcomeWizard + mockEventSource
  // NOTE: Do NOT call setupCommonRoutes - it uses page.route() which
  // intercepts before the addInitScript fetch override in setupScanWorkflow
  test.beforeEach(async ({ page }) => {
    await skipWelcomeWizard(page);
    await mockEventSource(page);
  });

  test('complete workflow: add import path → scan → organize', async ({
    page,
  }) => {
    // Arrange
    await setupScanWorkflow(page, {
      scanBooks: [
        {
          id: 'scan-1',
          title: 'Import Book 1',
          author_name: 'Test Author',
          file_path: '/test/audiobooks/book1.m4b',
          created_at: new Date().toISOString(),
          updated_at: new Date().toISOString(),
        },
        {
          id: 'scan-2',
          title: 'Import Book 2',
          author_name: 'Test Author',
          file_path: '/test/audiobooks/book2.m4b',
          created_at: new Date().toISOString(),
          updated_at: new Date().toISOString(),
        },
        {
          id: 'scan-3',
          title: 'Import Book 3',
          author_name: 'Test Author',
          file_path: '/test/audiobooks/book3.m4b',
          created_at: new Date().toISOString(),
          updated_at: new Date().toISOString(),
        },
      ],
    });

    // Act: add import path and scan
    await page.goto(settingsPath('paths'));
    await page.getByRole('button', { name: 'Add Import Path' }).click();
    await page.getByLabel('Folder Path').fill('/test/audiobooks');
    await page.getByRole('button', { name: 'Add Path' }).click();
    await expect(page.getByText('/test/audiobooks')).toBeVisible();
    await page.getByRole('button', { name: 'Scan' }).click();

    // Assert: scan progress and completion
    await expect(page.getByRole('button', { name: 'Scanning...' })).toBeVisible();
    await expect(page.getByText(/Scan complete/)).toBeVisible();

    // Act: filter import books and organize
    await page.goto(paths.library);
    await page.waitForLoadState('networkidle');
    await page.getByRole('button', { name: /filters/i }).click();
    await page.getByLabel('Library State').click();
    await page.getByRole('option', { name: 'Imported', exact: true }).click();
    // Close the filter drawer, then WAIT for its modal backdrop to stop being
    // visible, before touching anything behind it.
    //
    // Escape starts a close transition. Until it finishes, MUI's full-page
    // backdrop is still in the DOM swallowing pointer events, so the Select All
    // click lands on the backdrop and times out after 30s with
    //   <div class="MuiBackdrop-root MuiModal-backdrop"> from
    //   <div aria-hidden="true" class="MuiDrawer-root MuiDrawer-modal ...">
    //   subtree intercepts pointer events
    // chromium stopped failing once CI dropped to one worker (#2249); webkit is
    // slower and kept failing, so this wait is required rather than belt-and-
    // braces.
    //
    // UPDATE 2026-08-10 — the worker count was never the cause, only a way to
    // change the odds. This close could STALL outright: the backdrop stayed
    // visible past any timeout, on an idle 48-core host, at 17/20 runs under
    // contention. That was a real product defect (a dead, unclickable page for
    // the user, not just a red test) and is fixed by giving MuiDrawer
    // `exit: 0` in web/src/theme.ts. This wait stays: it is correct, and it is
    // the assertion that would catch a regression.
    //
    // The assertion shape is load-bearing and two obvious forms are both wrong:
    //   toBeHidden()   -> strict-mode violation: Sidebar renders its content
    //                     TWICE (temporary Drawer + permanent one), so the
    //                     selector matches two nodes.
    //   toHaveCount(0) -> never converges: MUI keeps the backdrop MOUNTED and
    //                     merely hides it, so the count sits at 2 forever.
    // Counting only the VISIBLE matches is correct for both: it tolerates any
    // number of drawers and does not care whether MUI unmounts or hides.
    await page.keyboard.press('Escape');
    await expect(
      page
        .locator('.MuiDrawer-modal .MuiBackdrop-root')
        .filter({ visible: true }),
    ).toHaveCount(0, { timeout: 15000 });
    await expect(page.getByText('Import Book 1')).toBeVisible();
    // The Library's first tag-facets request settles asynchronously after the
    // page loads, and the panel it mounts shifts Select All down; wait for it so
    // the checkbox is not moved out from under the click. check()
    // (not click()) so a click that does not take fails here, naming the
    // checkbox, rather than 30s later on the button that never appeared.
    await waitForTagPanel(page);
    await page.getByLabel('Select All').check();
    await page.getByRole('button', { name: 'Organize Selected' }).click();
    await page
      .getByRole('button', { name: 'Organize Selected' })
      .last()
      .click();

    // Assert: organize progress and success
    await expect(page.getByText('Organized 3 of 3')).toBeVisible();
    await waitForToast(page, 'Successfully organized 3 audiobooks.');

    // Close the organize dialog before proceeding
    await page.getByRole('button', { name: 'Close' }).click();

    // Act: filter organized and confirm
    await page.getByRole('button', { name: /filters/i }).click();
    await page.getByLabel('Library State').click();
    await page.getByRole('option', { name: 'Organized' }).click();
    await page.keyboard.press('Escape'); // Close dropdown
    await page.keyboard.press('Escape'); // Close filter drawer

    // Assert
    await expect(page.getByText('Import Book 1')).toBeVisible();

    // Act: verify import state is empty
    await page.getByRole('button', { name: /filters/i }).click();
    await page.getByLabel('Library State').click();
    await page.getByRole('option', { name: 'Imported', exact: true }).click();
    await page.keyboard.press('Escape'); // Close dropdown
    await page.keyboard.press('Escape'); // Close filter drawer

    // Assert
    await expect(page.getByText(/no audiobooks found/i).first()).toBeVisible();
  });

  test('scan operation: start, monitor progress, complete', async ({
    page,
  }) => {
    // Arrange
    await setupScanWorkflow(page, { scanBooks: [] });
    await page.goto(settingsPath('paths'));
    await page.getByRole('button', { name: 'Add Import Path' }).click();
    await page.getByLabel('Folder Path').fill('/test/books');
    await page.getByRole('button', { name: 'Add Path' }).click();

    // Act
    await page.getByRole('button', { name: 'Scan' }).click();

    // Assert
    await expect(page.getByRole('button', { name: 'Scanning...' })).toBeVisible();
    await expect(page.getByText(/Scan complete/)).toBeVisible();
  });

  test('scan operation: cancel in progress', async ({ page }) => {
    // Arrange
    await setupScanWorkflow(page, {
      scanBooks: [
        {
          id: 'scan-1',
          title: 'Import Book 1',
          author_name: 'Test Author',
          file_path: '/test/cancel/book1.m4b',
          created_at: new Date().toISOString(),
          updated_at: new Date().toISOString(),
        },
      ],
    });
    await page.goto(settingsPath('paths'));
    await page.getByRole('button', { name: 'Add Import Path' }).click();
    await page.getByLabel('Folder Path').fill('/test/cancel');
    await page.getByRole('button', { name: 'Add Path' }).click();

    // Act
    await page.getByRole('button', { name: 'Scan' }).click();
    await expect(page.getByRole('button', { name: 'Scanning...' })).toBeVisible();
    await page.getByRole('button', { name: 'Cancel Scan' }).click();
    await page
      .getByRole('dialog', { name: 'Cancel Scan' })
      .getByRole('button', { name: 'Cancel Scan' })
      .click();

    // Assert
    await expect(page.getByText(/Scan cancelled/)).toBeVisible();
    await page.goto(paths.library);
    await page.waitForLoadState('networkidle');
    await expect(page.getByText('Import Book 1')).toBeVisible();
  });

  test('scan operation: handles errors gracefully', async ({ page }) => {
    // Arrange
    await setupScanWorkflow(page, {
      scanBooks: [
        {
          id: 'scan-2',
          title: 'Import Book 2',
          author_name: 'Test Author',
          file_path: '/test/corrupt/book2.m4b',
          created_at: new Date().toISOString(),
          updated_at: new Date().toISOString(),
        },
      ],
      scanErrors: ['Corrupt file: book2.m4b'],
    });
    await page.goto(settingsPath('paths'));
    await page.getByRole('button', { name: 'Add Import Path' }).click();
    await page.getByLabel('Folder Path').fill('/test/corrupt');
    await page.getByRole('button', { name: 'Add Path' }).click();

    // Act
    await page.getByRole('button', { name: 'Scan' }).click();

    // Assert. The scan itself completes and the path row reports it.
    await expect(page.getByText(/Scan complete/)).toBeVisible();

    // ...and the per-file failure it hit is reachable from the row: the
    // error list is read back off the operation's log (warn lines whose attrs
    // carry file_path and reason) once the operation is terminal.
    await page.getByRole('button', { name: 'View Errors' }).click();
    await expect(page.getByText(/Corrupt file: book2\.m4b/)).toBeVisible();
  });

  test('organize operation: moves files to library root', async ({
    page,
  }) => {
    // Arrange
    const baseBook = generateTestBooks(1)[0];
    const importBook = {
      ...baseBook,
      id: 'import-1',
      title: 'Import Book 1',
      library_state: 'imported',
      marked_for_deletion: false,
      file_path: '/imports/import-book-1.m4b',
    };
    await setupLibraryWithBooks(page, [importBook], {
      config: { root_dir: '/library' },
    });

    await page.goto(paths.library);
    await page.waitForLoadState('networkidle');
    await waitForTagPanel(page);

    // Act
    await page.getByLabel('Select Import Book 1').check();
    await page.getByRole('button', { name: 'Organize Selected' }).click();
    await page
      .getByRole('button', { name: 'Organize Selected' })
      .last()
      .click();

    // Assert
    await waitForToast(page, 'Successfully organized 1 audiobooks.');
    await page
      .getByRole('dialog', { name: 'Organize Selected Audiobooks' })
      .getByRole('button', { name: 'Close' })
      .click();
    await page
      .getByRole('heading', { name: 'Import Book 1', exact: true })
      .click();
    await page.getByRole('tab', { name: 'Files' }).click();
    // The Files tab shows the path in its table and again under the table, so
    // the table cell is the one asserted.
    await expect(
      page.getByRole('cell', { name: '/library/import-book-1.m4b' })
    ).toBeVisible();
  });

  // REMOVED 2026-08-09: 'organize operation: handles duplicate files'. It
  // clicked a Book Detail tab named /Versions/ and asserted
  // 'Part of version group with 2 books.'. BookDetail.tsx:1014-1015 renders only
  // Info and Files & History, and that string appears nowhere in web/src — all
  // that survives of the group summary is a bare "Version Group Linked" chip
  // with no count. Same removal as the two dropped from
  // version-management.spec.ts; see
  // todo.d/20260809-version-group-navigation-and-summary.md.

  test('organize operation: rollback on error', async ({ page }) => {
    // Arrange
    const books = generateTestBooks(3).map((book, index) => ({
      ...book,
      id: `import-${index + 1}`,
      title: `Import Book ${index + 1}`,
      library_state: 'imported',
      organize_error: index === 2 ? 'Disk full' : undefined,
    }));
    await setupLibraryWithBooks(page, books, {
      config: { root_dir: '/library' },
    });

    await page.goto(paths.library);
    await page.waitForLoadState('networkidle');
    await waitForTagPanel(page);

    // Act
    await page.getByLabel('Select Import Book 1').check();
    await page.getByLabel('Select Import Book 2').check();
    await page.getByLabel('Select Import Book 3').check();
    await page.getByRole('button', { name: 'Organize Selected' }).click();
    await page
      .getByRole('button', { name: 'Organize Selected' })
      .last()
      .click();

    // Assert
    await expect(page.getByText('Organize Error')).toBeVisible();
    await expect(
      page.getByText('Failed to organize Import Book 3.')
    ).toBeVisible();
    await page.getByRole('button', { name: 'Rollback' }).click();
    await waitForToast(page, 'Rollback complete.');
    await page
      .getByRole('dialog', { name: 'Organize Selected Audiobooks' })
      .getByRole('button', { name: 'Close' })
      .click();
    // Drive the filter from the URL rather than the Filters button: three books
    // are still selected at this point, and BatchToolbar replaces the header row
    // whenever a selection is active, so that button is not rendered.
    await page.goto(libraryPath('state=imported'));
    await page.waitForLoadState('networkidle');

    // Verify books are back in import state
    await expect(page.getByLabel('Select Import Book 1')).toBeVisible();
  });
});
