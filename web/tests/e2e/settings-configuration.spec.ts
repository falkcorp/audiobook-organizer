// file: web/tests/e2e/settings-configuration.spec.ts
// guid: ab83d28e-beb5-4288-821f-7bf82704f4b9

import { test, expect, type Page } from '@playwright/test';
import {
  setupMockApi,
} from './utils/test-helpers';
import { settingsPath, urlEndsWith } from './utils/paths';
import { openSettingsPanel } from './utils/settingsPanels';

const BLOCKED_HASH = 'a'.repeat(64);

const baseFilesystem = {
  '/': {
    path: '/',
    items: [
      { name: 'home', path: '/home', is_dir: true, excluded: false },
      { name: 'library', path: '/library', is_dir: true, excluded: false },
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
  '/home': {
    path: '/home',
    items: [
      { name: 'user', path: '/home/user', is_dir: true, excluded: false },
    ],
  },
  '/home/user': {
    path: '/home/user',
    items: [
      {
        name: 'audiobooks',
        path: '/home/user/audiobooks',
        is_dir: true,
        excluded: false,
      },
    ],
  },
  '/home/user/audiobooks': {
    path: '/home/user/audiobooks',
    items: [],
  },
};

// Opens the shell's Settings page at the books Library panel (/settings/books.library), the
// panel ABO's Settings page opened on; tests that need another panel switch to it through
// the panel list (openSettingsPanel).
const openSettings = async (
  page: Page,
  options: Parameters<typeof setupMockApi>[1] = {}
) => {
  await setupMockApi(page, options);
  await page.goto(settingsPath('library'));
  await page.waitForLoadState('networkidle');
};

test.describe('Settings Configuration', () => {
  test.beforeEach(async () => {
    // Note: beforeEach doesn't do setup here
    // Each test calls openSettings() which handles all mock setup
    // This prevents conflicts between Phase 1 (real API) and Phase 2 (mocked API)
  });

  test('loads settings page with all sections', async ({ page }) => {
    // Arrange
    await openSettings(page, {
      blockedHashes: [
        {
          hash: BLOCKED_HASH,
          reason: 'Duplicate',
          created_at: '2026-01-25T12:00:00Z',
        },
      ],
    });

    // Act + Assert
    await expect(page.getByText('Library Settings')).toBeVisible();
    await expect(page.getByText('Scan Settings')).toBeVisible();

    // Import paths moved off the Library tab onto their own "Paths" tab
    // (PathsSettingsTab.tsx:108). The Library tab now just points at it — its
    // copy reads "Import paths are configured in File Manager."
    await openSettingsPanel(page, 'paths');
    await expect(
      page.getByText('Import Paths (Watch Locations)')
    ).toBeVisible();

    await openSettingsPanel(page, 'metadata');
    await expect(page.getByText('Metadata Settings')).toBeVisible();

    await openSettingsPanel(page, 'security');
    await expect(page.getByText('Blocked File Hashes')).toBeVisible();

    await openSettingsPanel(page, 'system');
    await expect(page.getByText('System Information')).toBeVisible();
  });

  test('updates library root directory', async ({ page }) => {
    // Arrange
    await openSettings(page, {
      config: { root_dir: '/library' },
    });

    // Act
    await page.getByLabel('Library Path').fill('/new/library/path');
    await page.getByRole('button', { name: 'Save Settings' }).click();

    // Assert
    await expect(page.getByText('Settings saved successfully!')).toBeVisible();

    await page.reload();
    await page.waitForLoadState('networkidle');
    await expect(page.getByLabel('Library Path')).toHaveValue(
      '/new/library/path'
    );
  });

  test('browses for library root directory', async ({ page }) => {
    // Arrange
    await openSettings(page, {
      config: { root_dir: '/' },
      filesystem: baseFilesystem,
    });

    // Act
    await page.getByRole('button', { name: 'Browse Server' }).click();
    await expect(
      page.getByRole('dialog', { name: 'Browse Server Filesystem' })
    ).toBeVisible();

    await page.getByText('home', { exact: true }).click();
    await page.getByText('user', { exact: true }).click();
    await page.getByText('audiobooks', { exact: true }).click();

    await page.getByRole('button', { name: 'Select Folder' }).click();

    // Assert
    await expect(page.getByLabel('Library Path')).toHaveValue(
      '/home/user/audiobooks'
    );
  });

  test('updates OpenAI API key', async ({ page }) => {
    // Arrange
    await openSettings(page, {
      config: { openai_api_key: '' },
    });

    // Act
    await openSettingsPanel(page, 'metadata');
    await page
      .getByLabel('Enable AI-powered filename parsing')
      .click();
    await page.getByLabel('OpenAI API Key').fill('sk-test1234');
    await page.getByRole('button', { name: 'Save Settings' }).click();

    // Assert
    await expect(page.getByText('Settings saved successfully!')).toBeVisible();
    await expect(page.getByLabel('OpenAI API Key')).toHaveValue('');
    await expect(page.getByPlaceholder(/^Saved/)).toBeVisible();
  });

  test('tests OpenAI connection', async ({ page }) => {
    // Arrange
    await openSettings(page);

    // Act
    await openSettingsPanel(page, 'metadata');
    await page
      .getByLabel('Enable AI-powered filename parsing')
      .click();
    await page.getByLabel('OpenAI API Key').fill('sk-test1234');
    await page.getByRole('button', { name: 'Save Settings' }).click();
    await expect(page.getByLabel('OpenAI API Key')).toHaveValue('');
    await page.getByRole('button', { name: 'Test Connection' }).click();

    // Assert
    await expect(page.getByText('Connection successful')).toBeVisible();
  });

  test('handles OpenAI connection failure', async ({ page }) => {
    // Arrange
    await openSettings(page, {
      failures: { openaiTest: 401 },
    });

    // Act
    await openSettingsPanel(page, 'metadata');
    await page
      .getByLabel('Enable AI-powered filename parsing')
      .click();
    await page.getByLabel('OpenAI API Key').fill('sk-test1234');
    await page.getByRole('button', { name: 'Save Settings' }).click();
    await expect(page.getByLabel('OpenAI API Key')).toHaveValue('');
    await page.getByRole('button', { name: 'Test Connection' }).click();

    // Assert
    await expect(page.getByText('Connection failed')).toBeVisible();
  });

  test('configures scan settings: file extensions', async ({ page }) => {
    // Arrange
    await openSettings(page);

    // Act
    await page.getByLabel('Add extension').fill('.opus');
    await page.getByRole('button', { name: 'Add' }).first().click();
    await page.getByRole('button', { name: 'Save Settings' }).click();

    // Assert
    await expect(page.getByText('Settings saved successfully!')).toBeVisible();
    await page.reload();
    await page.waitForLoadState('networkidle');
    await expect(page.getByText('.opus')).toBeVisible();
  });

  test('configures scan settings: exclude patterns', async ({ page }) => {
    // Arrange
    await openSettings(page);

    // Act
    await page.getByLabel('Add exclude pattern').fill('*_preview.m4b');
    // Click the Add button next to the exclude pattern input (not the Add Import Path button)
    const excludeSection = page.getByText('Exclude Patterns').locator('..');
    await excludeSection.getByRole('button', { name: 'Add' }).click();
    await page.getByRole('button', { name: 'Save Settings' }).click();

    // Assert
    await expect(page.getByText('Settings saved successfully!')).toBeVisible();
    await page.reload();
    await page.waitForLoadState('networkidle');
    await expect(page.getByText('*_preview.m4b')).toBeVisible();
  });

  test('views blocked hashes list', async ({ page }) => {
    // Arrange
    await openSettings(page, {
      blockedHashes: [
        {
          hash: BLOCKED_HASH,
          reason: 'Duplicate',
          created_at: '2026-01-25T12:00:00Z',
        },
      ],
    });

    // Act
    await openSettingsPanel(page, 'security');

    // Assert
    await expect(page.getByText('Duplicate')).toBeVisible();
  });

  test('adds hash to blocked list manually', async ({ page }) => {
    // Arrange
    await openSettings(page, { blockedHashes: [] });

    // Act
    await openSettingsPanel(page, 'security');
    await page.getByRole('button', { name: 'Block Hash' }).click();
    await page.getByLabel('File Hash (SHA256)').fill(BLOCKED_HASH);
    await page.getByLabel('Reason').fill('Duplicate');
    await page.getByRole('button', { name: 'Block Hash' }).last().click();

    // Assert
    await expect(page.getByText('Hash blocked successfully')).toBeVisible();
    await expect(page.getByText('Duplicate')).toBeVisible();
  });

  test('removes hash from blocked list', async ({ page }) => {
    // Arrange
    await openSettings(page, {
      blockedHashes: [
        {
          hash: BLOCKED_HASH,
          reason: 'Duplicate',
          created_at: '2026-01-25T12:00:00Z',
        },
      ],
    });

    // Act
    await openSettingsPanel(page, 'security');
    await page.getByTitle('Unblock this hash').click();
    await page.getByRole('button', { name: 'Unblock' }).click();

    // Assert
    await expect(page.getByText('Hash unblocked successfully')).toBeVisible();
  });

  test('views system information', async ({ page }) => {
    // Arrange
    await openSettings(page);

    // Act
    await openSettingsPanel(page, 'system');

    // Assert
    await expect(page.getByText('Operating System')).toBeVisible();
    await expect(page.getByText('Go Version')).toBeVisible();
  });

  test('exports settings configuration', async ({ page }) => {
    // Arrange
    await openSettings(page);

    // Act
    await page.getByRole('button', { name: 'Export Settings' }).click();

    // Assert
    await expect(page.getByText('Settings exported.')).toBeVisible();
  });

  test('imports settings configuration', async ({ page }) => {
    // Arrange
    await openSettings(page);

    const importPayload = {
      root_dir: '/imported/library',
      supported_extensions: ['.m4b', '.mp3'],
      exclude_patterns: ['*_preview.m4b'],
    };

    // Act
    await page.getByRole('button', { name: 'Import Settings' }).click();
    const input = page.locator('input[type="file"]');
    await input.setInputFiles({
      name: 'settings.json',
      mimeType: 'application/json',
      buffer: Buffer.from(JSON.stringify(importPayload)),
    });

    await expect(page.getByRole('dialog')).toBeVisible();
    await page.getByRole('dialog').getByRole('button', { name: 'Import Settings' }).click();

    // Assert
    await expect(
      page.getByText('Settings imported successfully.')
    ).toBeVisible();
    await expect(page.getByLabel('Library Path')).toHaveValue(
      '/imported/library'
    );
  });

  test('resets settings to defaults', async ({ page }) => {
    // Arrange
    await openSettings(page);

    // Act
    await page.getByLabel('Library Path').fill('/custom/path');
    page.once('dialog', (dialog) => dialog.accept());
    await page.getByRole('button', { name: 'Reset to Defaults' }).click();

    // Assert
    await expect(page.getByLabel('Library Path')).toHaveValue('/path/to/audiobooks/library');
  });

  test('shows unsaved changes warning', async ({ page }) => {
    // Arrange
    await openSettings(page);

    // Act: leave Settings through the shell's sidebar with an unsaved edit. The prompt is
    // the shell's (settingsHost.tsx UnsavedGuard); books' own guard went at F9-03.
    await page.getByLabel('Library Path').fill('/unsaved/path');
    await page.getByRole('button', { name: 'Home', exact: true }).click();

    // Assert
    const prompt = page.getByRole('dialog', { name: 'Unsaved changes' });
    await expect(prompt).toBeVisible();
    await expect(prompt.getByRole('button', { name: 'Stay' })).toBeVisible();
    await expect(prompt.getByRole('button', { name: 'Leave without saving' })).toBeVisible();
    await expect(prompt.getByRole('button', { name: 'Save and leave' })).toBeVisible();

    // Stay keeps the page and the edit.
    await prompt.getByRole('button', { name: 'Stay' }).click();
    await expect(prompt).not.toBeVisible();
    await expect(page).toHaveURL(urlEndsWith(settingsPath('library')));
    await expect(page.getByLabel('Library Path')).toHaveValue('/unsaved/path');
  });

  test('switching panels keeps an unsaved edit and raises no prompt', async ({ page }) => {
    // Arrange
    await openSettings(page);

    // Act: every books panel shares one form, so moving between panels is not leaving.
    await page.getByLabel('Library Path').fill('/unsaved/path');
    await openSettingsPanel(page, 'metadata');
    await openSettingsPanel(page, 'library');

    // Assert
    await expect(page.getByRole('dialog', { name: 'Unsaved changes' })).not.toBeVisible();
    await expect(page.getByLabel('Library Path')).toHaveValue('/unsaved/path');
  });

  test('Discard Changes puts back the loaded settings', async ({ page }) => {
    // Arrange
    await openSettings(page, { config: { root_dir: '/library' } });
    const discard = page.getByRole('button', { name: 'Discard Changes' });
    await expect(discard).toBeDisabled();

    // Act
    await page.getByLabel('Library Path').fill('/unsaved/path');
    await expect(discard).toBeEnabled();
    await discard.click();

    // Assert
    await expect(page.getByLabel('Library Path')).toHaveValue('/library');
    await expect(discard).toBeDisabled();
  });

  test('reports the server refusing a library path that does not exist', async ({ page }) => {
    // Arrange: the SPA no longer pre-checks the path through the deleted
    // /filesystem/browse; PUT /config checks the books-library root and refuses.
    await openSettings(page, {
      failures: { filesystem: 404 },
    });
    const alerts: string[] = [];
    page.on('dialog', (d) => {
      alerts.push(d.message());
      void d.dismiss();
    });

    // Act
    await page.getByLabel('Library Path').fill('/fake/path');
    await page.getByRole('button', { name: 'Save Settings' }).click();

    // Assert
    await expect.poll(() => alerts.join('\n')).toContain('must be an absolute path that exists');
    await expect(page.getByText('Settings saved successfully!')).not.toBeVisible();
    await expect(page.getByLabel('Library Path')).toHaveValue('/fake/path');
  });

  test('validates API key format', async ({ page }) => {
    // Arrange
    await openSettings(page);

    // Act
    await openSettingsPanel(page, 'metadata');
    await page
      .getByLabel('Enable AI-powered filename parsing')
      .click();
    await page.getByLabel('OpenAI API Key').fill('invalid');
    await page.getByRole('button', { name: 'Save Settings' }).click();

    // Assert
    await expect(page.getByText('Invalid API key format.')).toBeVisible();
  });
});
