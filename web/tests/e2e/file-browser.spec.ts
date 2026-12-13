// file: web/tests/e2e/file-browser.spec.ts
// guid: bbd8bdb0-5dc1-448f-a520-def03ae76825

import { test, expect, type Page } from '@playwright/test';
import {
  setupMockApi,
  signedInAdminAuth,
} from './utils/test-helpers';
import { paths } from './utils/paths';

// Since the F7-09 flip the picker lists over core's GET
// /api/core/v1/library/browse (web/src/services/libraryBrowse.ts): "/" lists
// the registered roots (the library root is the mock config's root_dir,
// /library), and inside a root only directories come back, with no disk
// figures and no exclusion flags. The fixture below still holds files and a
// disk_info block: the mock drops them as core does, so the tests that need
// them are fixme'd until a books route serves them again (TODO.md
// F7-09-PICKER).
const filesystem = {
  '/library': {
    path: '/library',
    items: [
      { name: 'Fantasy', path: '/library/Fantasy', is_dir: true, excluded: false },
      { name: 'temp', path: '/library/temp', is_dir: true, excluded: false },
      {
        name: 'readme.txt',
        path: '/library/readme.txt',
        is_dir: false,
        size: 1024,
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
  '/library/Fantasy': {
    path: '/library/Fantasy',
    items: [
      {
        name: 'Sanderson',
        path: '/library/Fantasy/Sanderson',
        is_dir: true,
        excluded: false,
      },
      {
        name: 'Tolkien',
        path: '/library/Fantasy/Tolkien',
        is_dir: true,
        excluded: false,
      },
      {
        name: 'book1.m4b',
        path: '/library/Fantasy/book1.m4b',
        is_dir: false,
        size: 1024 * 1024,
        excluded: false,
      },
    ],
  },
  '/library/temp': {
    path: '/library/temp',
    items: [],
  },
};

const dialog = (page: Page) =>
  page.getByRole('dialog').filter({ hasText: 'Import Audiobook File' });

/** The library root as the root listing names it (exact: the page has "Library" headings too). */
const libraryRoot = (page: Page) =>
  dialog(page).getByRole('button', { name: 'Library', exact: true });

const openImportFileBrowser = async (page: Page) => {
  await setupMockApi(page, { filesystem, books: [] });
  await page.goto(paths.library);
  await page.waitForLoadState('networkidle');
  await page.getByRole('button', { name: 'Import Files' }).first().click();
  await expect(dialog(page)).toBeVisible();
};

test.describe('File Browser', () => {
  test('lists the registered roots at the top', async ({ page }) => {
    // Arrange
    await openImportFileBrowser(page);

    // Act + Assert
    await expect(libraryRoot(page)).toBeVisible();
  });

  test('navigates into a root and its subdirectories, which list folders only', async ({ page }) => {
    // Arrange
    await openImportFileBrowser(page);

    // Act
    await libraryRoot(page).click();

    // Assert — core's listing carries directories only.
    await expect(dialog(page).getByRole('button', { name: 'Fantasy' })).toBeVisible();
    await expect(dialog(page).getByRole('button', { name: 'temp' })).toBeVisible();
    await expect(dialog(page).getByText('readme.txt')).not.toBeVisible();

    await dialog(page).getByRole('button', { name: 'Fantasy' }).click();
    await expect(dialog(page).getByRole('button', { name: 'Sanderson' })).toBeVisible();
    await expect(dialog(page).getByText('book1.m4b')).not.toBeVisible();
  });

  test('navigates up directory hierarchy', async ({ page }) => {
    // Arrange
    await openImportFileBrowser(page);
    await libraryRoot(page).click();
    await dialog(page).getByRole('button', { name: 'Fantasy' }).click();

    // Act — the breadcrumb's "library" segment is the root's directory.
    await dialog(page).locator('nav').getByRole('button', { name: 'library', exact: true }).click();

    // Assert
    await expect(dialog(page).getByRole('button', { name: 'Fantasy' })).toBeVisible();
  });

  test('creates excluded folder marker', async ({ page }) => {
    // Arrange
    await openImportFileBrowser(page);
    await libraryRoot(page).click();
    const excludeCall = page.waitForRequest(
      (req) => req.url().includes('/api/v1/filesystem/exclude') && req.method() === 'POST'
    );

    // Act
    await dialog(page).getByRole('button', { name: 'temp' }).click({ button: 'right' });
    await page.getByRole('menuitem', { name: 'Exclude from scan' }).click();

    // Assert
    expect((await excludeCall).postDataJSON()).toMatchObject({ path: '/library/temp' });
    await expect(page.getByText('Folder excluded from scan.')).toBeVisible();
  });

  // Core's listing carries no exclusion flag, so an excluded folder is not
  // marked and "Include in scan" is never offered (the marker can only be
  // removed through DELETE /api/v1/filesystem/exclude directly).
  test.fixme('removes excluded folder marker', async ({ page }) => {
    await openImportFileBrowser(page);
    await libraryRoot(page).click();
    await dialog(page).getByRole('button', { name: 'temp' }).click({ button: 'right' });
    await page.getByRole('menuitem', { name: 'Exclude from scan' }).click();
    await expect(dialog(page).getByText('Excluded', { exact: true })).toBeVisible();

    await dialog(page).getByRole('listitem').filter({ hasText: 'temp' }).click({ button: 'right' });
    await page.getByRole('menuitem', { name: 'Include in scan' }).click();

    await expect(page.getByText('Folder included in scan.')).toBeVisible();
    await expect(dialog(page).getByText('Excluded', { exact: true })).not.toBeVisible();
  });

  // Core's listing carries no disk figures.
  test.fixme('shows disk space information', async ({ page }) => {
    await openImportFileBrowser(page);
    await libraryRoot(page).click();

    await expect(dialog(page).getByText(/Available\s+[\d.]+\s+[KMGT]?B/i)).toBeVisible();
    await expect(dialog(page).getByText(/Library\s+[\d.]+\s+[KMGT]?B/i)).toBeVisible();
  });

  test('filters entries by regex', async ({ page }) => {
    // Arrange
    await openImportFileBrowser(page);
    await libraryRoot(page).click();
    await dialog(page).getByRole('button', { name: 'Fantasy' }).click();

    // Act
    await dialog(page).getByLabel('Search (regex)').fill('^San');

    // Assert
    await expect(dialog(page).getByRole('button', { name: 'Sanderson' })).toBeVisible();
    await expect(dialog(page).getByRole('button', { name: 'Tolkien' })).not.toBeVisible();
  });

  test('selects folder as import path', async ({ page }) => {
    // Arrange
    // Signed in: adding an import path is refused under auth-off (SEC5-8).
    await setupMockApi(page, { filesystem, importPaths: [], auth: signedInAdminAuth() });
    await page.goto(paths.settings);
    await page.waitForLoadState('networkidle');

    // Act — import paths moved onto a dedicated "Paths" tab in Settings.
    await page.getByRole('tab', { name: 'Paths' }).click();
    await page.getByRole('button', { name: 'Add Import Path' }).click();
    await page
      .getByRole('button', { name: 'Browse Server Filesystem' })
      .click();
    const addDialog = page.getByRole('dialog').filter({ hasText: 'Add Import Path' });
    await addDialog.getByRole('button', { name: 'Library', exact: true }).click();
    await addDialog.getByRole('button', { name: 'Fantasy' }).click();
    await addDialog.getByRole('button', { name: 'Add Path' }).click();

    // Assert
    await expect(page.getByText('/library/Fantasy')).toBeVisible();
  });
});
