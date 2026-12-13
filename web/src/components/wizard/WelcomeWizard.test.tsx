// file: web/src/components/wizard/WelcomeWizard.test.tsx
// guid: 3f1a7d20-6c4e-4c8a-9a1b-2e5d7c0f9b34

import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { WelcomeWizard } from './WelcomeWizard';
import * as api from '../../services/api';

// The wizard's step 2 renders ToolsPanel and its browser dialogs render
// ServerFileBrowser; both fetch on mount. Stub them so this test exercises the
// OpenAI-key validation path and nothing else.
vi.mock('../tools/ToolsPanel', () => ({
  ToolsPanel: () => <div data-testid="tools-panel" />,
}));
vi.mock('../common/ServerFileBrowser', () => ({
  ServerFileBrowser: () => <div data-testid="server-file-browser" />,
}));

vi.mock('../../services/api', async () => {
  const actual = await vi.importActual<typeof api>('../../services/api');
  return {
    ...actual,
    getAppVersion: vi.fn(),
    validateOpenAIKey: vi.fn(),
    updateConfig: vi.fn(),
  };
});

vi.mock('../../services/coreIntegrations', async () => ({
  ...(await vi.importActual<typeof import('../../services/coreIntegrations')>(
    '../../services/coreIntegrations'
  )),
  setInstanceSecret: vi.fn(),
}));
import * as integrations from '../../services/coreIntegrations';

/** The library path has no server-side default since /filesystem/home is gone: type one. */
async function fillLibraryPath() {
  fireEvent.change(await screen.findByLabelText('Library Path'), {
    target: { value: '/library/gotham' },
  });
}

// A syntactically plausible but non-real placeholder key.
const TEST_KEY = 'sk-test-0001';

/** Advance the wizard from step 0 to the "AI Setup (Optional)" step. */
async function gotoAIStep() {
  render(<WelcomeWizard open onComplete={vi.fn()} />);
  await screen.findByText('AI Setup (Optional)');
  await fillLibraryPath();
  const next = () => screen.getByRole('button', { name: /^next$/i });
  fireEvent.click(next());
  fireEvent.click(next());
  return await screen.findByLabelText(/OpenAI API Key/i);
}

describe('WelcomeWizard — OpenAI key validation stays server-side (SEC-9)', () => {
  let fetchSpy: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(api.getAppVersion).mockResolvedValue('0.0.0-test');
    // Any direct network call from the component lands here so we can prove the
    // raw key never leaves the browser addressed to OpenAI.
    fetchSpy = vi.fn().mockResolvedValue({ ok: true, json: async () => ({}) });
    vi.stubGlobal('fetch', fetchSpy);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('never sends the typed key to api.openai.com and calls the backend instead', async () => {
    const keyField = await gotoAIStep();
    vi.mocked(api.validateOpenAIKey).mockResolvedValue({ valid: true });

    fireEvent.change(keyField, { target: { value: TEST_KEY } });
    fireEvent.click(screen.getByRole('button', { name: /test connection/i }));

    // Wait for the POSITIVE first. An "expect nothing happened" inside waitFor
    // passes on its first tick, before the component could have called
    // anything, so the negative assertions below are only meaningful once the
    // validation handler has demonstrably run.
    await waitFor(() => {
      expect(api.validateOpenAIKey).toHaveBeenCalledWith(TEST_KEY);
    });

    // The SEC-9 assertion: the raw key must never leave the browser on a direct
    // network call — to OpenAI or to anywhere else. Filtering on the key rather
    // than on the string 'api.openai.com' is strictly broader (a proxy, a
    // subdomain or a redirect target would still be caught) and it drops the
    // hostname literal that CodeQL reads as an incomplete URL check
    // (js/incomplete-url-substring-sanitization).
    const leakedCalls = fetchSpy.mock.calls.filter((call) =>
      JSON.stringify(call).includes(TEST_KEY)
    );
    expect(leakedCalls).toEqual([]);

    // Stronger still, and the reason the filter above can be trusted: this path
    // issues no direct fetch at all, so there is no request for the key to ride
    // on. Measured, not assumed — see the commit that introduced this line.
    expect(fetchSpy).not.toHaveBeenCalled();
    expect(await screen.findByText(/API key is valid and working/i)).toBeInTheDocument();
  });

  it('renders the existing error alert when the backend reports the key is invalid', async () => {
    const keyField = await gotoAIStep();
    vi.mocked(api.validateOpenAIKey).mockResolvedValue({ valid: false, error: 'invalid_api_key' });

    fireEvent.change(keyField, { target: { value: TEST_KEY } });
    fireEvent.click(screen.getByRole('button', { name: /test connection/i }));

    expect(await screen.findByText(/Invalid API key or connection failed/i)).toBeInTheDocument();
    expect(api.validateOpenAIKey).toHaveBeenCalledWith(TEST_KEY);
  });

  it('renders the existing error alert when the backend call itself fails', async () => {
    const keyField = await gotoAIStep();
    vi.mocked(api.validateOpenAIKey).mockRejectedValue(new Error('could not verify'));

    fireEvent.change(keyField, { target: { value: TEST_KEY } });
    fireEvent.click(screen.getByRole('button', { name: /test connection/i }));

    expect(await screen.findByText(/Invalid API key or connection failed/i)).toBeInTheDocument();
  });
});

describe('WelcomeWizard — a refused library root', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(api.getAppVersion).mockResolvedValue('0.0.0-test');
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue({ ok: true, json: async () => ({}) }));
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('tells the person what the server said, and stays on the wizard', async () => {
    const alertSpy = vi.spyOn(window, 'alert').mockImplementation(() => {});
    const onComplete = vi.fn();
    vi.mocked(api.updateConfig).mockRejectedValue(
      new api.ApiError('root_dir: must be an absolute path that exists — nothing was saved', 422)
    );
    render(<WelcomeWizard open onComplete={onComplete} />);
    await screen.findByText('AI Setup (Optional)');
    await fillLibraryPath();
    for (let i = 0; i < 4; i++) {
      fireEvent.click(screen.getByRole('button', { name: /^next$/i }));
    }
    fireEvent.click(await screen.findByRole('button', { name: /complete setup/i }));
    await waitFor(() => expect(alertSpy).toHaveBeenCalledTimes(1));
    expect(String(alertSpy.mock.calls[0][0])).toContain(
      'root_dir: must be an absolute path that exists'
    );
    expect(onComplete).not.toHaveBeenCalled();
    alertSpy.mockRestore();
  });
});

describe('WelcomeWizard — the setup is ONE config write', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(api.getAppVersion).mockResolvedValue('0.0.0-test');
    vi.mocked(api.updateConfig).mockResolvedValue({} as never);
    vi.mocked(integrations.setInstanceSecret).mockResolvedValue({} as never);
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue({ ok: true, json: async () => ({}) }));
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  async function complete(typedKey: string) {
    const onComplete = vi.fn();
    render(<WelcomeWizard open onComplete={onComplete} />);
    await screen.findByText('AI Setup (Optional)');
    await fillLibraryPath();
    fireEvent.click(screen.getByRole('button', { name: /^next$/i }));
    fireEvent.click(screen.getByRole('button', { name: /^next$/i }));
    if (typedKey) {
      fireEvent.change(await screen.findByLabelText(/OpenAI API Key/i), {
        target: { value: typedKey },
      });
    }
    for (let i = 0; i < 2; i++) {
      fireEvent.click(screen.getByRole('button', { name: /^next$/i }));
    }
    fireEvent.click(await screen.findByRole('button', { name: /complete setup/i }));
    await waitFor(() => expect(onComplete).toHaveBeenCalledTimes(1));
  }

  // The server lets a first-run caller (no user yet) write only the wizard's keys,
  // and only until setup_complete is set, so AI parsing travels in the same
  // request as setup_complete. The key itself is the ai/openai instance's since
  // the F7-09 flip (R12): it is stored first, through the instance PUT, and AI
  // parsing is turned on only when that succeeded.
  it('stores the key on the ai/openai instance, then sends AI parsing with setup_complete', async () => {
    await complete(TEST_KEY);
    expect(integrations.setInstanceSecret).toHaveBeenCalledWith(
      'ai',
      'openai',
      'api_key',
      TEST_KEY
    );
    expect(api.updateConfig).toHaveBeenCalledTimes(1);
    const body = vi.mocked(api.updateConfig).mock.calls[0][0] as Record<string, unknown>;
    expect(body.setup_complete).toBe(true);
    expect(body).not.toHaveProperty('secrets');
    expect(JSON.stringify(body)).not.toContain(TEST_KEY);
    expect(body.enable_ai_parsing).toBe(true);
    expect(typeof body.root_dir).toBe('string');
  });

  it('still completes the setup, without AI parsing, when the key write is refused', async () => {
    vi.mocked(integrations.setInstanceSecret).mockRejectedValue(
      new api.ApiError('this needs an interactive admin', 403)
    );
    await complete(TEST_KEY);
    const body = vi.mocked(api.updateConfig).mock.calls[0][0] as Record<string, unknown>;
    expect(body.setup_complete).toBe(true);
    expect(body).not.toHaveProperty('enable_ai_parsing');
  });

  it('sends no key and no AI parsing when none was typed, still in one request', async () => {
    await complete('');
    expect(api.updateConfig).toHaveBeenCalledTimes(1);
    const body = vi.mocked(api.updateConfig).mock.calls[0][0] as Record<string, unknown>;
    expect(body.setup_complete).toBe(true);
    expect(body).not.toHaveProperty('secrets');
    expect(body).not.toHaveProperty('enable_ai_parsing');
    expect(integrations.setInstanceSecret).not.toHaveBeenCalled();
  });
});
