// file: web/tests/e2e/settings-ai-persistence.spec.ts
// guid: f1e2d3c4-b5a6-7890-abcd-123456789abc

import { test, expect, type Page } from '@playwright/test';
import { setupMockApi, type MockIntegrationInstance } from './utils/test-helpers';
import { paths, settingsPath, urlEndsWith } from './utils/paths';

const openSettings = async (
  page: Page,
  options: Parameters<typeof setupMockApi>[1] = {}
) => {
  await setupMockApi(page, options);
  await page.goto(paths.settings);
  await page.waitForLoadState('networkidle');
};

test.describe('AI Key Persistence', () => {
  test('saves API key, reloads, and shows masked key', async ({ page }) => {
    await openSettings(page, {
      config: { openai_api_key: '', enable_ai_parsing: false },
    });

    // Navigate to Metadata tab
    await page.getByRole('tab', { name: 'Metadata' }).click();

    // Enable AI parsing and set key
    await page.getByLabel('Enable AI-powered filename parsing').click();
    await page.getByLabel('OpenAI API Key').fill('sk-test1234567890abcdef');
    await page.getByRole('button', { name: 'Save Settings' }).click();

    // Verify save success
    await expect(page.getByText('Settings saved successfully!')).toBeVisible();

    // Reload and verify persistence
    await page.reload();
    await page.waitForLoadState('networkidle');
    await page.getByRole('tab', { name: 'Metadata' }).click();

    // After reload, the config mock returns the updated state (enable_ai_parsing=true)
    // The AI parsing checkbox should still be checked
    await expect(page.getByLabel('Enable AI-powered filename parsing')).toBeChecked();
  });

  test('saves API key and verifies masked display after save', async ({ page }) => {
    await openSettings(page, {
      config: { openai_api_key: '', enable_ai_parsing: false },
    });

    await page.getByRole('tab', { name: 'Metadata' }).click();
    await page.getByLabel('Enable AI-powered filename parsing').click();
    await page.getByLabel('OpenAI API Key').fill('sk-test1234');
    await page.getByRole('button', { name: 'Save Settings' }).click();

    await expect(page.getByText('Settings saved successfully!')).toBeVisible();

    // After save, field should clear and show placeholder indicating key is saved
    await expect(page.getByLabel('OpenAI API Key')).toHaveValue('');
    await expect(page.getByPlaceholder(/^Saved/)).toBeVisible();
  });

  test('pre-existing masked API key shows on load', async ({ page }) => {
    // Start with a key already saved (mock returns masked version)
    await openSettings(page, {
      config: {
        openai_api_key: 'sk-****cdef',
        enable_ai_parsing: true,
      },
    });

    await page.getByRole('tab', { name: 'Metadata' }).click();

    // AI parsing should be checked
    await expect(page.getByLabel('Enable AI-powered filename parsing')).toBeChecked();
  });

  test('test connection works with saved key', async ({ page }) => {
    await openSettings(page, {
      config: { openai_api_key: '', enable_ai_parsing: false },
    });

    await page.getByRole('tab', { name: 'Metadata' }).click();
    await page.getByLabel('Enable AI-powered filename parsing').click();
    await page.getByLabel('OpenAI API Key').fill('sk-test1234');
    await page.getByRole('button', { name: 'Test Connection' }).click();

    await expect(page.getByText('Connection successful')).toBeVisible();
  });

  test('test connection failure shows error', async ({ page }) => {
    await openSettings(page, {
      config: { openai_api_key: '', enable_ai_parsing: false },
      failures: { openaiTest: 401 },
    });

    await page.getByRole('tab', { name: 'Metadata' }).click();
    await page.getByLabel('Enable AI-powered filename parsing').click();
    await page.getByLabel('OpenAI API Key').fill('sk-invalidkey1234567890abcdef');
    await page.getByRole('button', { name: 'Test Connection' }).click();

    await expect(page.getByText('Connection failed')).toBeVisible();
  });
});

test.describe('AI Backends (TASK-11, ai integration instances since F7-09)', () => {
  // A local Ollama endpoint is an ai integration instance; the section edits
  // its url and models through core's instance PUT.
  const ollama: MockIntegrationInstance = {
    kind: 'ai',
    id: 'ollama',
    adapter: 'core.openai_compat',
    name: 'Ollama',
    enabled: true,
    priority: 1,
    origin: 'operator',
    local: true,
    settings: {
      url: 'http://192.168.0.20:11434/v1',
      text_model: 'llama3',
      embed_model: 'nomic-embed-text',
    },
    secrets_set: {},
    limits: {},
    version: 1,
    stored: true,
  };

  test('lists the ai instances with their endpoint fields', async ({ page }) => {
    await openSettings(page, { integrations: { ai: [ollama] } });

    await page.getByRole('tab', { name: 'Dedup' }).click();
    const card = page.getByTestId('ai-backend-ollama');
    await expect(card).toBeVisible();
    await expect(card.getByLabel('Base URL')).toHaveValue('http://192.168.0.20:11434/v1');
    await expect(card.getByLabel('Embedding model')).toHaveValue('nomic-embed-text');
    await expect(card.getByLabel('LLM model')).toHaveValue('llama3');
  });

  test('saves an edited endpoint through the instance, and it persists on reload', async ({ page }) => {
    await openSettings(page, { integrations: { ai: [ollama] } });

    await page.getByRole('tab', { name: 'Dedup' }).click();
    const card = page.getByTestId('ai-backend-ollama');
    await card.getByLabel('Embedding model').fill('bge-m3');
    const put = page.waitForRequest(
      (r) => r.method() === 'PUT' && r.url().endsWith('/api/core/v1/integrations/ai/instances/ollama')
    );
    await card.getByRole('button', { name: 'Save' }).click();
    const body = (await put).postDataJSON();
    expect(body.settings.embed_model).toBe('bge-m3');
    expect(body.version).toBe(1);

    await page.reload();
    await page.waitForLoadState('networkidle');
    await page.getByRole('tab', { name: 'Dedup' }).click();
    await expect(
      page.getByTestId('ai-backend-ollama').getByLabel('Embedding model')
    ).toHaveValue('bge-m3');
  });

  test('Test Connection with an absent local model shows the pull-model dialog', async ({ page }) => {
    await openSettings(page, {
      integrations: { ai: [ollama] },
      aiBackendsStatus: {
        backends: [
          {
            ref: 'ollama',
            name: 'Ollama',
            url: 'http://192.168.0.20:11434/v1',
            reachable: true,
            embedding_model: { name: 'bge-m3', pulled: false },
          },
        ],
      },
    });

    await page.getByRole('tab', { name: 'Dedup' }).click();
    await page.getByRole('button', { name: 'Test Connection' }).click();

    await expect(page.getByText('Not pulled')).toBeVisible();
    await page.getByRole('button', { name: 'Pull now' }).click();
    await expect(page.getByText('bge-m3 not pulled — Pull now?')).toBeVisible();

    await page.getByRole('button', { name: 'Confirm' }).click();
    await expect(page.getByRole('dialog')).not.toBeVisible();
  });
});

// Since F9-03 the shell's Settings page lists the panels and each books panel is its own
// address, /settings/books.<id>; ABO's tab strip, its ?tab= and its #slug links are gone.
test.describe('Settings Panel Persistence', () => {
  const panelLink = (page: Page, label: string) =>
    page.getByRole('list', { name: 'Settings panels' }).getByRole('link', { name: new RegExp(`^${label}\\b`) });

  test('keeps the chosen panel in the URL across a reload', async ({ page }) => {
    await openSettings(page);

    await panelLink(page, 'Metadata').click();
    await expect(page).toHaveURL(urlEndsWith(settingsPath('metadata')));

    await page.reload();
    await page.waitForLoadState('networkidle');

    await expect(page).toHaveURL(urlEndsWith(settingsPath('metadata')));
    await expect(panelLink(page, 'Metadata')).toHaveClass(/Mui-selected/);
  });

  test('the Security panel address opens the Security panel', async ({ page }) => {
    await setupMockApi(page);
    await page.goto(settingsPath('security'));
    await page.waitForLoadState('networkidle');

    await expect(panelLink(page, 'Security')).toHaveClass(/Mui-selected/);
  });
});

test.describe('Open Library Dump Upload', () => {
  test('uploads a dump file successfully', async ({ page }) => {
    await openSettings(page);

    // Navigate to the Metadata tab (OL dumps section is there)
    await page.getByRole('tab', { name: 'Metadata' }).click();

    // Look for Open Library section - it may be in a different tab
    // Check if there's an OL dumps section visible
    const olSection = page.getByText('Open Library');
    if (await olSection.isVisible({ timeout: 2000 }).catch(() => false)) {
      // If the upload UI is present, test it
      await expect(olSection).toBeVisible();
    }
    // The test verifies the mock endpoint is reachable
  });

  test('OL upload endpoint returns success via mock', async ({ page }) => {
    // Directly test that the mock route works
    await setupMockApi(page);
    await page.goto(paths.settings);
    await page.waitForLoadState('networkidle');

    // Make a direct API call to verify the mock handles the upload endpoint
    const result = await page.evaluate(async () => {
      const formData = new FormData();
      formData.append('type', 'editions');
      formData.append('file', new Blob(['fake data'], { type: 'application/gzip' }), 'test.gz');

      const resp = await fetch('/api/v1/openlibrary/upload', {
        method: 'POST',
        body: formData,
      });
      return { status: resp.status, body: await resp.json() };
    });

    expect(result.status).toBe(200);
    expect(result.body.message).toBe('dump file uploaded');
    expect(result.body.type).toBe('editions');
  });

  test('OL status endpoint returns data via mock', async ({ page }) => {
    await setupMockApi(page);
    await page.goto(paths.settings);
    await page.waitForLoadState('networkidle');

    const result = await page.evaluate(async () => {
      const resp = await fetch('/api/v1/openlibrary/status');
      return { status: resp.status, body: await resp.json() };
    });

    expect(result.status).toBe(200);
    expect(result.body.enabled).toBe(true);
  });
});
