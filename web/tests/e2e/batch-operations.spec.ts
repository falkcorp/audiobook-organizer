// file: web/tests/e2e/batch-operations.spec.ts
// guid: 5d6e7f80-9a0b-1c2d-3e4f-5a6b7c8d9e0f

import { test, expect, type Locator, type Page } from '@playwright/test';
import {
  generateTestBooks,
  setupLibraryWithBooks,
  waitForTagPanel,
  waitForToast,
} from './utils/test-helpers';
import { paths } from './utils/paths';

const arrangeLibrary = async (page: Page, count = 40) => {
  const books = generateTestBooks(count);
  await setupLibraryWithBooks(page, books);
  await page.goto(paths.library);
  await page.waitForLoadState('networkidle');
  // Every test here clicks a selection control next; the Browse-by-Tag panel
  // mounting shifts them, so let the layout settle first.
  await waitForTagPanel(page);
  return books;
};

function getBookCheckboxes(page: Page): Locator {
  return page.getByRole('checkbox', { name: /Select Test Book/ });
}

async function selectFirstBooks(page: Page, count: number): Promise<void> {
  const checkboxes = getBookCheckboxes(page);
  for (let i = 0; i < count; i += 1) {
    await checkboxes.nth(i).click();
  }
}

async function getFirstBookLabel(page: Page): Promise<string> {
  const label = await getBookCheckboxes(page)
    .first()
    .getAttribute('aria-label');
  return label || 'Select Test Book 1';
}

/**
 * NOTE: the "N selected" chip is rendered TWICE in the tree, so a bare
 * getByText('1 selected') is a strict-mode violation ("resolved to 2
 * elements"). These assertions use .first() — the behaviour under test is that
 * the count is displayed, not how many places display it. If the duplication
 * is itself unintended, that is a UI question, not a test one.
 */
test.describe('Batch Operations', () => {
  // Setup handled by arrangeLibrary() → setupLibraryWithBooks() → setupMockApi()
  // (includes skipWelcomeWizard + mockEventSource + setupMockApiRoutes)

  test('selects single book with checkbox', async ({ page }) => {
    // Arrange
    await arrangeLibrary(page);

    // Act
    await selectFirstBooks(page, 1);

    // Assert
    await expect(page.getByText('1 selected').first()).toBeVisible();
  });

  test('selects multiple books with individual checkboxes', async ({
    page,
  }) => {
    // Arrange
    await arrangeLibrary(page);

    // Act
    await selectFirstBooks(page, 5);

    // Assert
    await expect(page.getByText('5 selected').first()).toBeVisible();
  });

  test('selects all books on current page', async ({ page }) => {
    // Arrange
    await arrangeLibrary(page);

    // Act
    await page.getByLabel('Select All').click();

    // Assert
    await expect(page.getByText('20 selected').first()).toBeVisible();
  });

  test('deselects all books', async ({ page }) => {
    // Arrange
    await arrangeLibrary(page);
    await page.getByLabel('Select All').click();

    // Act
    await page.getByRole('button', { name: 'Deselect' }).click();

    // Assert — BatchToolbar returns null at selectedCount === 0
    // so there is no "0 selected" chip to find. Its
    // absence is what an empty selection looks like now.
    await expect(page.getByRole('button', { name: 'Batch Edit' })).toHaveCount(0);
    await expect(page.getByText(/\d+ selected/)).toHaveCount(0);
  });

  test('selection persists across page navigation', async ({ page }) => {
    // Arrange
    await arrangeLibrary(page);
    const firstLabel = await getFirstBookLabel(page);
    await selectFirstBooks(page, 1);

    // Act. Wait for each page to render before leaving it: clicking "1"
    // while page 2's request is still in flight aborts that request and races
    // the re-render, and on a loaded CI runner page 1's rows were not back
    // within the assertion's 5 s (2026-11-04, #4365: "element(s) not found").
    await page.getByRole('button', { name: '2' }).click();
    await expect(page.getByLabel(firstLabel, { exact: true })).toHaveCount(0);
    await expect(getBookCheckboxes(page).first()).toBeVisible();
    await page.getByRole('button', { name: '1' }).click();
    await expect(getBookCheckboxes(page).first()).toBeVisible();

    // Assert
    await expect(page.getByLabel(firstLabel, { exact: true })).toBeChecked();
  });

  // REMOVED 2026-08-09: the five 'bulk fetch' tests
  //   - bulk fetches metadata for selected books
  //   - monitors bulk fetch progress
  //   - bulk fetch completes successfully and clears selection
  //   - bulk fetch handles partial failures
  //   - cancels bulk fetch operation
  //
  // All five drove a "Bulk Fetch Metadata" dialog with an in-dialog progress
  // counter. That dialog is UNREACHABLE: LibraryDialogs.tsx:920 renders
  // <Dialog open={bulkFetchDialogOpen}>, and setBulkFetchDialogOpen(true) does
  // not appear anywhere in web/src — the state is initialised to false at
  // Library.tsx:352 and only ever set back to false. handleBulkFetchMetadata
  // (Library.tsx:1218) is reachable only from that dead dialog.
  //
  // The flow was replaced by an async one: "Fetch Selected" calls
  // batchFetchCandidates, toasts "Click Review when complete", and a separate
  // "Review" button opens the candidates dialog once the cache is populated.
  // There is no synchronous progress dialog to assert on any more. Rewriting
  // these against the new flow would be new coverage, not repair, so they are
  // removed rather than rewritten. See todo.d/20260809-dead-bulk-fetch-dialog.md.

  test('batch updates metadata field for selected books', async ({ page }) => {
    // Arrange
    await arrangeLibrary(page);
    await selectFirstBooks(page, 3);

    // Act
    await page.getByRole('button', { name: 'Batch Edit' }).click();
    await page.getByRole('checkbox', { name: 'Language' }).check();
    await page.getByPlaceholder('Language').fill('en');
    await page.getByRole('button', { name: 'Update 3 audiobooks' }).click();

    // Assert
    await waitForToast(page, 'Updated metadata for 3 audiobooks.');
  });

  for (const from of ['bar', 'right-click menu']) {
    test(`Delete Selected from the ${from} asks, then moves books to the trash`, async ({ page }) => {
      await arrangeLibrary(page);
      await selectFirstBooks(page, 2);
      const deletes: string[] = [];
      page.on('request', (r) => {
        if (r.method() === 'DELETE') deletes.push(r.url());
      });

      if (from === 'bar') {
        await page.getByRole('button', { name: 'Delete Selected' }).click();
      } else {
        await getBookCheckboxes(page).first().click({ button: 'right' });
        await page.getByRole('menuitem', { name: 'Delete Selected' }).click();
      }
      const dialog = page.getByRole('dialog');
      await expect(dialog).toContainText('Move 2 selected book(s) to the trash?');
      await expect(dialog).toContainText('Their files stay on disk.');
      expect(deletes).toEqual([]);
      await dialog.getByRole('button', { name: 'Move to Trash' }).click();

      await waitForToast(page, 'Soft deleted 2 selected audiobooks.');
      // Without soft_delete the same route removes the book for good.
      expect(deletes).toHaveLength(2);
      for (const url of deletes) expect(url).toContain('soft_delete=true');
    });
  }

  test('batch restores soft-deleted books', async ({ page }) => {
    // Arrange
    const books = generateTestBooks(5).map((book, index) => ({
      ...book,
      marked_for_deletion: index < 3,
    }));
    await setupLibraryWithBooks(page, books);
    await page.goto(paths.library);
    await page.waitForLoadState('networkidle');
    await selectFirstBooks(page, 3);

    // Act
    await page.getByRole('button', { name: 'Restore Selected' }).click();

    // Assert
    await waitForToast(page, 'Restored 3 selected audiobooks.');
  });

  test('disables batch operations when no books selected', async ({ page }) => {
    // Arrange
    await arrangeLibrary(page);

    // Assert — batch operations are no longer *disabled* on an empty
    // selection, they are not rendered at all: BatchToolbar returns
    // null when selectedCount === 0, so the "Select books first" tooltip
    // wrapper this test used to hover no longer exists.
    await expect(page.getByRole('button', { name: 'Batch Edit' })).toHaveCount(0);
    await expect(
      page.getByRole('button', { name: 'Fetch Selected', exact: true })
    ).toHaveCount(0);
  });

  test('shows different batch actions based on selection state', async ({
    page,
  }) => {
    // Arrange
    const books = generateTestBooks(6).map((book, index) => ({
      ...book,
      marked_for_deletion: index % 2 === 0,
    }));
    await setupLibraryWithBooks(page, books);
    await page.goto(paths.library);
    await page.waitForLoadState('networkidle');
    await selectFirstBooks(page, 2);

    // Assert
    await expect(
      page.getByRole('button', { name: 'Delete Selected' })
    ).toBeEnabled();
    await expect(
      page.getByRole('button', { name: 'Restore Selected' })
    ).toBeEnabled();
  });

  test('selection actions stay in view at the end of a long list', async ({ page }) => {
    await arrangeLibrary(page);
    await selectFirstBooks(page, 2);
    const bar = page.getByTestId('floating-selection-bar');
    await expect(bar).toBeInViewport({ ratio: 1 });

    // Scroll everything on the page that scrolls, the list and the frame around it.
    await page.evaluate(() => {
      for (const el of document.querySelectorAll('*')) el.scrollTop = el.scrollHeight;
      window.scrollTo(0, document.documentElement.scrollHeight);
    });
    await expect(bar).toBeInViewport({ ratio: 1 });

    // The bar leaves room under the list: the page buttons are not beneath it.
    await page.getByRole('button', { name: 'Go to page 2' }).click();
    await expect(bar.getByText('2 selected')).toBeVisible();

    await bar.getByRole('button', { name: 'Clear selection' }).click();
    await expect(bar).toHaveCount(0);
  });

  test('right-click on a selected book acts on the whole selection', async ({ page }) => {
    await arrangeLibrary(page);
    await selectFirstBooks(page, 3);
    const cards = page.locator('[data-book-id]');

    // On the checkbox: that is where the pointer is after ticking it.
    await getBookCheckboxes(page).nth(1).click({ button: 'right' });
    const menu = page.getByRole('menu');
    await expect(menu.getByText('3 selected books')).toBeVisible();
    for (const name of ['Batch Edit', 'Link as Versions', 'Tag']) {
      await expect(menu.getByRole('menuitem', { name, exact: true })).toBeVisible();
    }
    await expect(menu.getByRole('menuitem', { name: 'Delete Selected' })).toBeEnabled();
    await menu.getByRole('menuitem', { name: 'Add to Playlist' }).click();
    await expect(page.getByRole('dialog')).toContainText('Add 3 Books to Playlist');
    await page.getByRole('button', { name: 'Cancel' }).click();
    await expect(page.getByRole('dialog')).toHaveCount(0);

    // A book outside the selection keeps its own menu.
    await cards.nth(4).click({ button: 'right' });
    await expect(page.getByRole('menuitem', { name: 'Open book' })).toBeVisible();
    await expect(page.getByRole('menuitem', { name: 'Batch Edit' })).toHaveCount(0);
    await page.keyboard.press('Escape');

    // The table view does the same.
    await page.getByRole('button', { name: 'list view' }).click();
    await page.getByRole('row').filter({ has: page.getByRole('checkbox', { checked: true }) })
      .last().click({ button: 'right' });
    await expect(menu.getByText('3 selected books')).toBeVisible();
  });
});
