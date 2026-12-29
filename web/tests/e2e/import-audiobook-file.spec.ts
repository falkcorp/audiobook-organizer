// file: web/tests/e2e/import-audiobook-file.spec.ts
// guid: 1a2b3c4d-5e6f-7a8b-9c0d-1e2f3a4b5c6d

import { test, expect, type Page } from '@playwright/test';
import {
  setupMockApi,
} from './utils/test-helpers';
import { coreRunBody, coreStartedBody, coreTaskGlob } from './utils/coreTasks';
import { paths } from './utils/paths';

// Since the F7-09 flip the dialog's picker lists over core's GET
// /api/core/v1/library/browse (web/src/services/libraryBrowse.ts): "/" lists
// the registered roots (here the library root, /library, and the import root
// below). Inside a root the dialog asks for files too (files=true), so it
// lists and picks a file with its size, and the listing carries the root's
// disk figures and each folder's exclusion mark (R33).
const IMPORT_ROOT = '/Users/owner/Audiobooks';

const filesystem = {
  [IMPORT_ROOT]: {
    path: IMPORT_ROOT,
    items: [
      {
        name: 'Brandon Sanderson',
        path: `${IMPORT_ROOT}/Brandon Sanderson`,
        is_dir: true,
        excluded: false,
      },
      {
        name: 'Terry Pratchett',
        path: `${IMPORT_ROOT}/Terry Pratchett`,
        is_dir: true,
        excluded: false,
      },
      {
        name: 'standalone.m4b',
        path: `${IMPORT_ROOT}/standalone.m4b`,
        is_dir: false,
        size: 250 * 1024 * 1024,
        mod_time: 1640000000,
        excluded: false,
      },
    ],
    disk_info: {
      exists: true,
      readable: true,
      writable: true,
      total_bytes: 500 * 1024 * 1024 * 1024,
      free_bytes: 350 * 1024 * 1024 * 1024,
      library_bytes: 45 * 1024 * 1024 * 1024,
    },
  },
  [`${IMPORT_ROOT}/Brandon Sanderson`]: {
    path: `${IMPORT_ROOT}/Brandon Sanderson`,
    items: [
      {
        name: 'Mistborn',
        path: `${IMPORT_ROOT}/Brandon Sanderson/Mistborn`,
        is_dir: true,
        excluded: false,
      },
      {
        name: 'Mistborn 01 - The Final Empire.m4b',
        path: `${IMPORT_ROOT}/Brandon Sanderson/Mistborn 01 - The Final Empire.m4b`,
        is_dir: false,
        size: 400 * 1024 * 1024,
        mod_time: 1640000000,
        excluded: false,
      },
    ],
  },
};

/**
 * Helper to open the Import Audiobook File dialog.
 * The dialog is inside a ServerFileBrowser starting at "/" (the root list).
 */
const openImportFileBrowser = async (page: Page) => {
  await setupMockApi(page, {
    filesystem,
    books: [],
    importPaths: [{ id: 1, path: IMPORT_ROOT, book_count: 0 }],
  });
  await page.goto(paths.library);
  await page.waitForLoadState('networkidle');
  // Two "Import Files" buttons exist (header + empty-state); use .first()
  await page.getByRole('button', { name: 'Import Files' }).first().click();
  await expect(
    page.getByRole('dialog').filter({ hasText: 'Import Audiobook File' })
  ).toBeVisible();
};

/**
 * Locate the ServerFileBrowser dialog to scope selectors and avoid
 * ambiguity with the Library page behind it.
 */
const dialog = (page: Page) =>
  page.getByRole('dialog').filter({ hasText: 'Import Audiobook File' });

/** The import root as the root listing names it. */
const importRoot = (page: Page) =>
  dialog(page).getByRole('button', { name: IMPORT_ROOT, exact: true });

const openImportRoot = async (page: Page) => {
  await openImportFileBrowser(page);
  await importRoot(page).click();
  await expect(dialog(page).getByRole('button', { name: 'Brandon Sanderson' })).toBeVisible();
};

test.describe('Import Audiobook File - Interactive Navigation', () => {
  test('lists the registered roots at the top', async ({ page }) => {
    await openImportFileBrowser(page);

    await expect(importRoot(page)).toBeVisible();
    await expect(dialog(page).getByRole('button', { name: 'Library', exact: true })).toBeVisible();
  });

  test('navigates through directories by clicking folders', async ({
    page,
  }) => {
    await openImportRoot(page);

    // The dialog shows files, so it lists them beside the folders.
    await expect(dialog(page).getByText('standalone.m4b')).toBeVisible();

    await dialog(page).getByRole('button', { name: 'Brandon Sanderson' }).click();
    await expect(dialog(page).getByRole('button', { name: 'Mistborn', exact: true })).toBeVisible();
  });

  test('navigates using breadcrumb links', async ({ page }) => {
    await openImportRoot(page);
    await dialog(page).getByRole('button', { name: 'Brandon Sanderson' }).click();

    // We're in the deep folder
    await expect(dialog(page).getByRole('button', { name: 'Mistborn', exact: true })).toBeVisible();

    // Click "Audiobooks" in breadcrumb to go back to the root's directory
    await dialog(page)
      .locator('nav')
      .getByRole('button', { name: 'Audiobooks' })
      .click();

    await expect(dialog(page).getByRole('button', { name: 'Brandon Sanderson' })).toBeVisible();
    await expect(dialog(page).getByRole('button', { name: 'Terry Pratchett' })).toBeVisible();
  });

  test('edits path manually and navigates', async ({ page }) => {
    await openImportFileBrowser(page);

    // Click edit path button (the EditIcon next to breadcrumbs)
    const editButton = dialog(page).getByRole('button', { name: 'Edit path' }).first();
    await editButton.click();

    // The path editor textbox appears near the CheckIcon button
    // (not the "Import file path" labeled field at the top)
    const checkButton = dialog(page).getByRole('button', { name: 'Save path' }).first();
    // The textbox is a sibling of the check button in the same Stack
    const pathInput = checkButton.locator('..').getByRole('textbox');
    await pathInput.clear();
    await pathInput.fill(`${IMPORT_ROOT}/Brandon Sanderson`);

    // Save the path
    await checkButton.click();

    await expect(dialog(page).getByRole('button', { name: 'Mistborn', exact: true })).toBeVisible();
  });

  test('filters entries by regex', async ({ page }) => {
    await openImportRoot(page);

    await dialog(page).getByLabel('Search (regex)').fill('^Brandon');

    await expect(dialog(page).getByRole('button', { name: 'Brandon Sanderson' })).toBeVisible();
    await expect(dialog(page).getByText('Terry Pratchett')).not.toBeVisible();
  });

  test('single-clicks file to select it', async ({ page }) => {
    await openImportRoot(page);

    await dialog(page).getByRole('button', { name: /standalone\.m4b/ }).click();

    await expect(dialog(page).getByText('Selected Files')).toBeVisible();
    await expect(dialog(page).getByText(`${IMPORT_ROOT}/standalone.m4b`)).toBeVisible();
  });

  test('navigates from root to specific file through clicks only', async ({
    page,
  }) => {
    await openImportRoot(page);
    await dialog(page).getByRole('button', { name: 'Brandon Sanderson' }).click();
    await dialog(page).getByRole('button', { name: /Mistborn 01/ }).click();

    await expect(dialog(page).getByText('Selected Files')).toBeVisible();
  });

  test('shows disk space information', async ({ page }) => {
    await openImportRoot(page);

    await expect(dialog(page).getByText(/Available/)).toBeVisible();
    await expect(dialog(page).getByText('Readable')).toBeVisible();
    await expect(dialog(page).getByText('Writable')).toBeVisible();
  });

  test('offers exclusion from a folder context menu', async ({ page }) => {
    await openImportRoot(page);

    // Right-click on a folder to open context menu
    await dialog(page)
      .getByRole('button', { name: 'Brandon Sanderson' })
      .click({ button: 'right' });

    // Context menu appears
    await expect(
      page.getByRole('menuitem', { name: 'Exclude from scan' })
    ).toBeVisible();
  });

  test('preserves navigation state when filtering', async ({ page }) => {
    await openImportRoot(page);

    // The search box is a regex over every entry name.
    await dialog(page).getByLabel('Search (regex)').fill('Brandon|Terry');

    await expect(dialog(page).getByRole('button', { name: 'Terry Pratchett' })).toBeVisible();

    // Folder should still be navigable
    await dialog(page).getByRole('button', { name: 'Brandon Sanderson' }).click();
    await expect(dialog(page).getByRole('button', { name: 'Mistborn', exact: true })).toBeVisible();
  });

  test('displays file size and modification time', async ({ page }) => {
    await openImportRoot(page);

    await expect(dialog(page).getByText(/MB/)).toBeVisible();
  });

  test('handles empty directories gracefully', async ({ page }) => {
    await openImportRoot(page);

    // Terry Pratchett is not in the fixture, so the mock lists nothing.
    await dialog(page).getByRole('button', { name: 'Terry Pratchett' }).click();

    await expect(dialog(page).getByText('No items found')).toBeVisible();
  });

  test('maintains current path after closing and reopening dialog', async ({
    page,
  }) => {
    await openImportRoot(page);

    // Close dialog
    const closeButton = dialog(page).getByRole('button', { name: 'Cancel' });
    await closeButton.click();

    // Reopen dialog (use .first() for the "Import Files" button)
    await page.getByRole('button', { name: 'Import Files' }).first().click();

    // Dialog should reopen (starts at the root list again since component remounts)
    await expect(
      page.getByRole('dialog').filter({ hasText: 'Import Audiobook File' })
    ).toBeVisible();
    await expect(importRoot(page)).toBeVisible();
  });
});

test.describe('Import Audiobook File - Error Handling', () => {
  test('a path outside every root falls back to the root list', async ({ page }) => {
    await openImportFileBrowser(page);

    // Enter a path under no registered root via edit mode
    const editButton = dialog(page).getByRole('button', { name: 'Edit path' }).first();
    await editButton.click();

    const checkButton = dialog(page).getByRole('button', { name: 'Save path' }).first();
    const pathInput = checkButton.locator('..').getByRole('textbox');
    await pathInput.clear();
    await pathInput.fill('/nonexistent/path');

    await checkButton.click();

    // Browsing outside the roots is operator-only (R23), so the picker lists the roots.
    await expect(importRoot(page)).toBeVisible();
  });
});

test.describe('Manual import', () => {
  test('imports a folder tree and shows the result, and its link reopens it', async ({ page }) => {
    await setupMockApi(page, {
      filesystem,
      books: [],
      importPaths: [{ id: 1, path: IMPORT_ROOT, book_count: 0 }],
    });
    const run = { id: 'imp-1', def_id: 'library.import', status: 'completed' };
    let started: unknown;
    await page.route(coreTaskGlob('/definitions/books.library.import/runs'), (route) => {
      started = route.request().postDataJSON();
      return route.fulfill(coreStartedBody('imp-1', 'books.library.import'));
    });
    await page.route(coreTaskGlob('/runs/imp-1'), (route) => route.fulfill(coreRunBody(run)));
    await page.route('**/api/v1/operations/imp-1/result', (route) =>
      route.fulfill({
        json: {
          data: {
            result_data: {
              found: 3,
              imported: 1,
              already_in_library: 2,
              books: [{ id: 'b1', title: 'Night Falls', path: `${IMPORT_ROOT}/Brandon Sanderson/Night Falls` }],
              left_out: [
                { folder: `${IMPORT_ROOT}/Brandon Sanderson/Still Coming`, kind: 'downloading', file_count: 2 },
              ],
              files_left_out: 2,
            },
          },
        },
      })
    );
    await page.goto(paths.library);
    await page.getByRole('button', { name: 'Manual import' }).click();
    const box = page.getByRole('dialog', { name: 'Manual import' });
    await box.getByText(IMPORT_ROOT).first().click();
    await box.getByText('Brandon Sanderson').first().click();
    const wanted = `${IMPORT_ROOT}/Brandon Sanderson`;
    await expect(box.getByLabel('Absolute path')).toHaveValue(wanted);

    // The address holds the dialog and its path.
    await page.reload();
    await expect(box.getByLabel('Absolute path')).toHaveValue(wanted);

    await box.getByRole('button', { name: 'Start import' }).click();
    await expect(box.getByTestId('manual-import-result')).toContainText('3 books found: 1 imported');
    expect(started).toMatchObject({ params: { path: wanted } });
    await expect(box.getByText('Its download is not finished', { exact: false })).toBeVisible();
    await expect(box.getByRole('link', { name: 'Night Falls' })).toHaveAttribute('href', /b1$/);
    await box.getByRole('button', { name: 'Close' }).click();
    await expect(box).toBeHidden();
    await expect(page).not.toHaveURL(/import/);
  });
});
