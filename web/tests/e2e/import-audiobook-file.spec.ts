// file: web/tests/e2e/import-audiobook-file.spec.ts
// guid: 1a2b3c4d-5e6f-7a8b-9c0d-1e2f3a4b5c6d

import { test, expect, type Page } from '@playwright/test';
import {
  setupMockApi,
} from './utils/test-helpers';
import { paths } from './utils/paths';

// Since the F7-09 flip the dialog's picker lists over core's GET
// /api/core/v1/library/browse (web/src/services/libraryBrowse.ts): "/" lists
// the registered roots (here the library root, /library, and the import root
// below), and inside a root only directories come back, with no sizes, no disk
// figures and no exclusion flags. So the dialog can browse but cannot list or
// pick a file; a file is imported by typing its path. The fixture keeps its
// files (the mock drops them as core does) and the tests that need them are
// fixme'd until a books route serves files again (TODO.md
// F7-09-PICKER).
const IMPORT_ROOT = '/Users/jdfalk/Audiobooks';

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

    // Folders only: core's listing carries no files.
    await expect(dialog(page).getByText('standalone.m4b')).not.toBeVisible();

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

  // Core's listing carries no files, so none can be clicked; a file is
  // imported by typing its path in "Import file path".
  test.fixme('single-clicks file to select it', async ({ page }) => {
    await openImportRoot(page);

    await dialog(page).getByRole('button', { name: /standalone\.m4b/ }).click();

    await expect(dialog(page).getByText('Selected Files')).toBeVisible();
    await expect(dialog(page).getByText(`${IMPORT_ROOT}/standalone.m4b`)).toBeVisible();
  });

  // As above: no file reaches the listing.
  test.fixme('navigates from root to specific file through clicks only', async ({
    page,
  }) => {
    await openImportRoot(page);
    await dialog(page).getByRole('button', { name: 'Brandon Sanderson' }).click();
    await dialog(page).getByRole('button', { name: /Mistborn 01/ }).click();

    await expect(dialog(page).getByText('Selected Files')).toBeVisible();
  });

  // Core's listing carries no disk figures.
  test.fixme('shows disk space information', async ({ page }) => {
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

  // Core's listing carries no files, so no size or time.
  test.fixme('displays file size and modification time', async ({ page }) => {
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
