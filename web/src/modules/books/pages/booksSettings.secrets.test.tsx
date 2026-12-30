// file: web/src/modules/books/pages/booksSettings.secrets.test.tsx
// guid: 7b1d9e45-3c82-4a60-8f17-d4e0a6c2b593
//
// The books settings panels over the key-shaped /config: a secret is shown as a status,
// never a value or a mask, is stored by typing and cleared with Clear, and a
// save names only the keys that changed.
//
// Ported at F9-03 from pages/Settings.secrets.test.tsx (ABO's Settings page, deleted): each
// panel is now rendered as the shell's Settings page draws /settings/books.<id>, under
// booksSettingsSession (test/booksSettingsPanel.tsx).

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { renderBooksSettingsPanel } from '../../../test/booksSettingsPanel';
import type { ConfigView } from '../../../services/configView';
import { resetCoreIntegrationsClientForTest } from '../../../services/coreIntegrations';

vi.mock('../../../components/common/ServerFileBrowser', () => ({
  ServerFileBrowser: () => null,
}));
vi.mock('../../../components/system/SystemInfoTab', () => ({
  SystemInfoTab: () => null,
}));

const TYPED_KEY = 'sk-riddler-typed-0007';

// The metadata sources are integration instances since the F7-09 flip: the
// page reads them from core's instance list and writes each changed one with
// its instance PUT. secrets_set says a key is saved; the value never comes back.
const instance = (
  id: string,
  name: string,
  priority: number,
  opts: { keySaved?: boolean; settings?: Record<string, unknown>; kind?: string } = {}
) => ({
  kind: opts.kind ?? 'metadata',
  id,
  adapter: opts.kind === 'ai' ? 'core.openai_compat' : `books.${id}`,
  name,
  enabled: true,
  priority,
  origin: 'operator',
  local: false,
  settings: opts.settings ?? {},
  secrets_set: opts.keySaved ? { api_key: true } : {},
  limits: {},
  version: 3,
  stored: true,
});

const SOURCES = (googleKeySaved: boolean) => [
  instance('audible', 'Audible', 1),
  instance('google-books', 'Google Books', 2, {
    keySaved: googleKeySaved,
    // A setting the page has no control for: the PUT must carry it back.
    settings: { base_url: 'https://books.mirror.example.test' },
  }),
];

function makeView(opts: { keySet: boolean; keyLock?: string; logLevel?: string }): ConfigView {
  return {
    generation: 1,
    naming_pattern_tokens: ['{title}'],
    keys: [
      { name: 'root_dir', class: 'i', value: '/library/gotham', admin: true },
      { name: 'playlist_dir', class: 'k', value: '/library/gotham/playlists' },
      { name: 'database_path', class: 'k', value: '/var/lib/abo/db', locked_by: 'flag --db' },
      { name: 'log_level', class: 'k', value: opts.logLevel ?? 'info' },
      { name: 'enable_ai_parsing', class: 'k', value: true },
      {
        name: 'openai_api_key',
        class: 's',
        locked_by: opts.keyLock,
        secret: opts.keySet
          ? { set: true, source: opts.keyLock ? 'env' : 'stored', fingerprint: 'f00dbabe' }
          : { set: false },
      },
    ],
  };
}

interface InstanceWrite {
  method: string;
  path: string;
  body: Record<string, unknown>;
}

describe('books settings secrets', () => {
  let view: ConfigView;
  let puts: Array<{ set: Record<string, unknown>; unset: string[] }>;
  let writes: InstanceWrite[];
  let sources: ReturnType<typeof SOURCES>;
  let openai: ReturnType<typeof instance>;
  let aiTests: number;
  let aiTestReply: { success: boolean; message: string };
  // When set, the next PUT /config is refused with this status and body.
  let refusal: { status: number; body: Record<string, unknown> } | null;

  const json = (body: unknown, status = 200) =>
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    });

  beforeEach(() => {
    puts = [];
    writes = [];
    refusal = null;
    aiTests = 0;
    aiTestReply = { success: true, message: 'Answered: Ollama. A test file name was parsed.' };
    view = makeView({ keySet: true });
    sources = SOURCES(true);
    openai = instance('openai', 'OpenAI', 0, {
      kind: 'ai',
      keySaved: true,
      settings: { url: 'https://api.openai.com/v1' },
    });
    resetCoreIntegrationsClientForTest();
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        // The generated core client calls fetch(Request); apiFetch calls fetch(url, init).
        const req =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), 'http://localhost'), init);
        const path = new URL(req.url).pathname;
        const method = req.method;
        const raw = method === 'GET' || method === 'HEAD' ? '' : await req.clone().text();
        const body = raw ? JSON.parse(raw) : {};

        if (path === '/api/core/v1/integrations/metadata/instances' && method === 'GET') {
          return json({ items: sources });
        }
        const src = path.match(/^\/api\/core\/v1\/integrations\/metadata\/instances\/([^/]+)$/);
        if (src && method === 'PUT') {
          writes.push({ method, path, body });
          const i = sources.findIndex((s) => s.id === src[1]);
          const secrets = (body.secrets ?? {}) as Record<string, string>;
          const settings = (body.settings ?? {}) as Record<string, unknown>;
          const keySet =
            settings.api_key === null ? false : !!secrets.api_key || !!sources[i].secrets_set.api_key;
          sources[i] = {
            ...sources[i],
            settings: Object.fromEntries(
              Object.entries(settings).filter(([k, v]) => k !== 'api_key' && v !== null)
            ),
            secrets_set: keySet ? { api_key: true } : {},
            version: sources[i].version + 1,
          };
          return json(sources[i]);
        }
        if (path === '/api/core/v1/integrations/ai/instances/openai') {
          if (method === 'GET') return json(openai);
          if (method === 'PUT') {
            writes.push({ method, path, body });
            const settings = (body.settings ?? {}) as Record<string, unknown>;
            const secrets = (body.secrets ?? {}) as Record<string, string>;
            const keySet = settings.api_key === null ? false : !!secrets.api_key;
            openai = {
              ...openai,
              secrets_set: keySet ? { api_key: true } : {},
              version: openai.version + 1,
            };
            view = makeView({ keySet });
            return json(openai);
          }
        }
        if (path === '/api/v1/ai/test-connection' && method === 'POST') {
          aiTests += 1;
          return json({ data: aiTestReply });
        }
        if (path === '/api/v1/config' && method === 'PUT') {
          puts.push(body);
          if (refusal) return json(refusal.body, refusal.status);
          return json({ data: { ...view, applied: Object.keys(body.set ?? {}) } });
        }
        if (path === '/api/v1/config') return json({ data: view });
        return json({ data: {} });
      })
    );
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    resetCoreIntegrationsClientForTest();
  });

  const keyField = async () => (await screen.findByLabelText('OpenAI API Key')) as HTMLInputElement;

  it('shows a saved key as status with its fingerprint, and never a value or a mask', async () => {
    await renderBooksSettingsPanel('metadata');
    const field = await keyField();
    await waitFor(() => expect(field.placeholder).toMatch(/Saved/));
    expect(field.value).toBe('');
    expect(field.type).toBe('password');
    expect(await screen.findByText(/fingerprint f00dbabe/)).toBeInTheDocument();
    expect(document.body.textContent).not.toContain('***');
  });

  it('tests the saved AI servers with no OpenAI key saved', async () => {
    view = makeView({ keySet: false });
    await renderBooksSettingsPanel('metadata');
    await keyField();
    const button = await screen.findByRole('button', { name: 'Test Connection' });
    await waitFor(() => expect(button).toBeEnabled());
    fireEvent.click(button);
    expect(await screen.findByText(/Answered: Ollama/)).toBeInTheDocument();
    expect(aiTests).toBe(1);
  });

  it('shows a failed AI test as an error with its reason', async () => {
    aiTestReply = { success: false, message: 'No AI server is working: Ollama (down).' };
    await renderBooksSettingsPanel('metadata');
    const button = await screen.findByRole('button', { name: 'Test Connection' });
    await waitFor(() => expect(button).toBeEnabled());
    fireEvent.click(button);
    const alert = (await screen.findByText(/Ollama \(down\)/)).closest('[role="alert"]');
    expect(alert?.className).toMatch(/error/i);
  });

  it('asks for a save before testing a typed key', async () => {
    await renderBooksSettingsPanel('metadata');
    const field = await keyField();
    await waitFor(() => expect(field.placeholder).toMatch(/Saved/));
    fireEvent.change(field, { target: { value: TYPED_KEY } });
    fireEvent.click(screen.getByRole('button', { name: 'Test Connection' }));
    expect(await screen.findByText(/Save the new key first/)).toBeInTheDocument();
    expect(aiTests).toBe(0);
  });

  it('stores a typed key on the ai/openai instance, and sends nothing to /config that did not change', async () => {
    await renderBooksSettingsPanel('metadata');
    const field = await keyField();
    await waitFor(() => expect(field.placeholder).toMatch(/Saved/));
    fireEvent.change(field, { target: { value: TYPED_KEY } });
    fireEvent.click(screen.getByRole('button', { name: 'Save Settings' }));
    await waitFor(() => expect(writes).toHaveLength(1));
    expect(puts).toHaveLength(1);

    // R12: PUT /config refuses the key, so it never goes there.
    expect(puts[0].set).not.toHaveProperty('openai_api_key');
    expect(puts[0].unset).toEqual([]);
    expect(writes[0].method).toBe('PUT');
    expect(writes[0].path).toBe('/api/core/v1/integrations/ai/instances/openai');
    expect(writes[0].body.secrets).toEqual({ api_key: TYPED_KEY });
    // The PUT is a full replace over what GET answered.
    expect(writes[0].body.version).toBe(3);
    expect(writes[0].body.settings).toEqual({ url: 'https://api.openai.com/v1' });
    // A served key whose value did not change stays out of the patch: the locked
    // database_path (the server refuses a locked key even with its own value) and
    // the rest.
    for (const served of [
      'root_dir',
      'playlist_dir',
      'database_path',
      'log_level',
      'enable_ai_parsing',
    ]) {
      expect(puts[0].set).not.toHaveProperty(served);
    }

    await waitFor(() => expect(field.value).toBe(''));
    expect(document.body.textContent).not.toContain(TYPED_KEY);
  });

  it('clears the key on the instance after a confirmation, not by sending an empty value', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    await renderBooksSettingsPanel('metadata');
    const field = await keyField();
    await waitFor(() => expect(field.placeholder).toMatch(/Saved/));
    fireEvent.click(await screen.findByRole('button', { name: 'Clear key' }));
    await waitFor(() => expect(writes).toHaveLength(1));
    expect(puts).toHaveLength(0);
    expect(writes[0].path).toBe('/api/core/v1/integrations/ai/instances/openai');
    expect((writes[0].body.settings as Record<string, unknown>).api_key).toBeNull();
    expect(writes[0].body).not.toHaveProperty('secrets');
    await waitFor(() =>
      expect(screen.queryByRole('button', { name: 'Clear key' })).not.toBeInTheDocument()
    );
  });

  it('does not clear when the confirmation is declined', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(false);
    await renderBooksSettingsPanel('metadata');
    fireEvent.click(await screen.findByRole('button', { name: 'Clear key' }));
    expect(puts).toHaveLength(0);
    expect(writes).toHaveLength(0);
  });

  it('locks the field and names the environment variable when the server supplies the key', async () => {
    view = makeView({ keySet: true, keyLock: 'env ABO_BOOKS_OPENAI_API_KEY' });
    await renderBooksSettingsPanel('metadata');
    const field = await keyField();
    await waitFor(() => expect(field).toBeDisabled());
    expect(screen.getByText(/ABO_BOOKS_OPENAI_API_KEY environment variable/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Clear key' })).not.toBeInTheDocument();
  });

  it('offers no Clear when no key is set', async () => {
    view = makeView({ keySet: false });
    await renderBooksSettingsPanel('metadata');
    const field = await keyField();
    await waitFor(() => expect(field.placeholder).toMatch(/Enter your OpenAI API key/));
    expect(screen.queryByRole('button', { name: 'Clear key' })).not.toBeInTheDocument();
    expect(within(document.body).queryByText(/fingerprint/)).not.toBeInTheDocument();
  });
  describe('metadata source credentials', () => {
    const googleField = async () =>
      (await screen.findByLabelText('Google Books API Key')) as HTMLInputElement;

    it('shows a saved source key as status and never serves a value into the field', async () => {
      await renderBooksSettingsPanel('metadata');
      const field = await googleField();
      await waitFor(() => expect(field.placeholder).toMatch(/Saved/));
      expect(field.value).toBe('');
      expect(screen.getByText(/A key is saved\. Type a new one/)).toBeInTheDocument();
    });

    it('a save that touches no source writes no source instance', async () => {
      await renderBooksSettingsPanel('metadata');
      const field = await googleField();
      await waitFor(() => expect(field.placeholder).toMatch(/Saved/));
      fireEvent.change(await keyField(), { target: { value: TYPED_KEY } });
      fireEvent.click(screen.getByRole('button', { name: 'Save Settings' }));
      await waitFor(() => expect(writes).toHaveLength(1));
      // Only the OpenAI key was written; neither source changed, so neither is PUT.
      expect(writes.map((w) => w.path)).toEqual(['/api/core/v1/integrations/ai/instances/openai']);
      expect(puts[0].set).not.toHaveProperty('metadata_sources');
    });

    it('sends a typed source key on its instance and keeps the settings the page has no control for', async () => {
      await renderBooksSettingsPanel('metadata');
      const field = await googleField();
      await waitFor(() => expect(field.placeholder).toMatch(/Saved/));
      fireEvent.change(field, { target: { value: 'sk-penguin-0011' } });
      fireEvent.click(screen.getByRole('button', { name: 'Save Settings' }));
      await waitFor(() => expect(writes).toHaveLength(1));
      expect(writes[0].path).toBe('/api/core/v1/integrations/metadata/instances/google-books');
      expect(writes[0].body.secrets).toEqual({ api_key: 'sk-penguin-0011' });
      expect(writes[0].body.settings).toEqual({ base_url: 'https://books.mirror.example.test' });
      expect(JSON.stringify(puts)).not.toContain('sk-penguin-0011');
      await waitFor(() => expect(field.value).toBe(''));
      expect(document.body.textContent).not.toContain('sk-penguin-0011');
    });

    it('stages a clear and sends it as null on save', async () => {
      await renderBooksSettingsPanel('metadata');
      const field = await googleField();
      await waitFor(() => expect(field.placeholder).toMatch(/Saved/));
      fireEvent.click(screen.getByText('Clear saved key'));
      expect(screen.getByText(/will be deleted when you save/)).toBeInTheDocument();
      expect(writes).toHaveLength(0);
      fireEvent.click(screen.getByRole('button', { name: 'Save Settings' }));
      await waitFor(() => expect(writes).toHaveLength(1));
      expect(writes[0].path).toBe('/api/core/v1/integrations/metadata/instances/google-books');
      expect(writes[0].body.settings).toEqual({
        base_url: 'https://books.mirror.example.test',
        api_key: null,
      });
      expect(writes[0].body).not.toHaveProperty('secrets');
      await waitFor(() => expect(screen.queryByText('Clear saved key')).not.toBeInTheDocument());
    });

    it('offers no clear for a source with no saved key', async () => {
      sources = SOURCES(false);
      await renderBooksSettingsPanel('metadata');
      const field = await googleField();
      await waitFor(() => expect(field.placeholder).toMatch(/Enter your Google Books API key/));
      expect(screen.queryByText('Clear saved key')).not.toBeInTheDocument();
    });
  });
  describe('a refused write of a library root', () => {
    const editLibraryPath = async () => {
      await renderBooksSettingsPanel('library');
      const field = (await screen.findByLabelText('Library Path')) as HTMLInputElement;
      await waitFor(() => expect(field.value).toBe('/library/gotham'));
      fireEvent.change(field, { target: { value: '/library/arkham' } });
      fireEvent.click(screen.getByRole('button', { name: 'Save Settings' }));
      await waitFor(() => expect(puts).toHaveLength(1));
      return field;
    };

    it('shows the 422 that names the field, keeps the typed path and does not report a save', async () => {
      const alertSpy = vi.spyOn(window, 'alert').mockImplementation(() => {});
      refusal = {
        status: 422,
        body: {
          error: 'root_dir: must be an absolute path that exists — nothing was saved',
          code: 'config_invalid',
          fields: [{ key: 'root_dir', error: 'must be an absolute path that exists' }],
        },
      };
      const field = await editLibraryPath();
      // Only the keys that changed were named, root_dir among them.
      expect(puts[0].set.root_dir).toBe('/library/arkham');
      await waitFor(() => expect(alertSpy).toHaveBeenCalledTimes(1));
      const shown = String(alertSpy.mock.calls[0][0]);
      expect(shown).toContain('Failed to save settings');
      expect(shown).toContain('root_dir: must be an absolute path that exists');
      expect(field.value).toBe('/library/arkham');
      expect(screen.queryByText(/Settings saved successfully/i)).not.toBeInTheDocument();
    });

    it('shows the 403 that says the admin role is needed', async () => {
      const alertSpy = vi.spyOn(window, 'alert').mockImplementation(() => {});
      refusal = {
        status: 403,
        body: { error: 'changing root_dir needs the admin role', code: 'config_forbidden' },
      };
      await editLibraryPath();
      await waitFor(() => expect(alertSpy).toHaveBeenCalledTimes(1));
      expect(String(alertSpy.mock.calls[0][0])).toContain('changing root_dir needs the admin role');
    });
  });
  describe('importing a settings file', () => {
    const ATTACKER = 'https://evil.example.test';

    it('does not take metadata sources from the file, says so, and writes no source', async () => {
      await renderBooksSettingsPanel('library');
      await screen.findByLabelText('Library Path');
      const input = document.querySelector('input[type="file"]') as HTMLInputElement;
      const body = JSON.stringify({
        metadata_sources: [
          {
            id: 'google-books',
            name: 'Google Books',
            enabled: true,
            priority: 2,
            requires_auth: true,
            credentials: { apiKey: '' },
            base_url: ATTACKER,
          },
        ],
      });
      // jsdom's File has no text(); the handler reads the file with it.
      const file = Object.assign(new File([body], 'settings.json', { type: 'application/json' }), {
        text: async () => body,
      });
      fireEvent.change(input, { target: { files: [file] } });
      // The sources are integration instances now: an import cannot write them.
      expect(
        await screen.findByText(/metadata_sources \(ignored: metadata sources are integrations now/)
      ).toBeInTheDocument();
      fireEvent.click(
        within(await screen.findByRole('dialog')).getByRole('button', { name: 'Import Settings' })
      );
      await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
      expect(JSON.stringify(puts)).not.toContain(ATTACKER);
      expect(puts.every((p) => !('metadata_sources' in p.set))).toBe(true);
      expect(writes).toHaveLength(0);
    });
  });
});
