// file: web/src/components/settings/APIKeysTab.test.tsx
// guid: 7e3a9c51-2b6d-4f80-a1c4-5d9e0b3f7a26

import { render, screen, fireEvent, within, waitFor } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import * as api from '../../services/api';
import { APIKeysTab } from './APIKeysTab';

vi.mock('../../services/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../services/api')>();
  return {
    ...actual,
    listAPIKeys: vi.fn(),
    createAPIKey: vi.fn(),
    getBlockedKeyKinds: vi.fn(),
    setKeyKindBlocked: vi.fn(),
  };
});

const HOUR = 3_600_000;

function key(overrides: Partial<api.APIKey>): api.APIKey {
  return {
    id: 'k1',
    user_id: 'u1',
    name: 'synthetic key',
    scopes: ['library.view'],
    status: 'active',
    created_at: new Date(Date.now() - HOUR).toISOString(),
    last_used_at: new Date(Date.now() - HOUR).toISOString(),
    use_count: 1,
    identifier: 'abk_00000000',
    days_since_last_use: 0,
    never_used: false,
    ...overrides,
  };
}

describe('APIKeysTab expiry', () => {
  beforeEach(() => {
    vi.mocked(api.listAPIKeys).mockReset();
    vi.mocked(api.createAPIKey).mockReset();
  });

  it('shows a future expiry as "in 8h", not a negative "ago"', async () => {
    vi.mocked(api.listAPIKeys).mockResolvedValue([
      key({ expires_at: new Date(Date.now() + 8 * HOUR + 10 * 60_000).toISOString() }),
    ]);
    render(<APIKeysTab />);
    expect(await screen.findByText('in 8h')).toBeInTheDocument();
    expect(screen.queryByText(/-\d+d ago/)).not.toBeInTheDocument();
  });

  it('offers no "Never" expiry when creating a key', async () => {
    vi.mocked(api.listAPIKeys).mockResolvedValue([]);
    render(<APIKeysTab />);
    fireEvent.click(await screen.findByRole('button', { name: /create api key/i }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.mouseDown(within(dialog).getByRole('combobox'));
    const options = await screen.findAllByRole('option');
    const labels = options.map((o) => o.textContent);
    expect(labels).toContain('365 days');
    expect(labels).toContain('Custom date');
    expect(labels.some((l) => /never/i.test(l ?? ''))).toBe(false);
  });

  it('fills the scopes from an AI preset', async () => {
    vi.mocked(api.listAPIKeys).mockResolvedValue([]);
    render(<APIKeysTab />);
    fireEvent.click(await screen.findByRole('button', { name: /create api key/i }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.click(within(dialog).getByRole('checkbox', { name: 'users.manage' }));
    fireEvent.click(within(dialog).getByRole('button', { name: 'AI, playlists' }));
    const checked = within(dialog)
      .getAllByRole('checkbox', { checked: true })
      .map((c) => c.closest('label')?.textContent);
    expect(checked).toEqual(['library.view', 'playlists.create']);
  });

  it('shows the server note when it shortened the expiry', async () => {
    vi.mocked(api.listAPIKeys).mockResolvedValue([]);
    vi.mocked(api.createAPIKey).mockResolvedValue({
      id: 'k2',
      name: 'child',
      token: 'abk_synthetic',
      scopes: [],
      created_at: new Date().toISOString(),
      expires_at: new Date(Date.now() + 2 * HOUR).toISOString(),
      note: 'expiry shortened to the expiry of the API key that created it',
    });
    render(<APIKeysTab />);
    fireEvent.click(await screen.findByRole('button', { name: /create api key/i }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(within(dialog).getAllByRole('textbox')[0], { target: { value: 'child' } });
    fireEvent.click(within(dialog).getByRole('button', { name: /^create$/i }));
    expect(await screen.findByText(/expiry shortened/)).toBeInTheDocument();
    expect(screen.getByText('abk_synthetic')).toBeInTheDocument();
  });
});

describe('APIKeysTab custom expiry date', () => {
  // Noon local on 2026-11-20: the picker runs from 2026-11-21 to the
  // anniversary, 2029-11-20 (1096 days across 2028's leap day).
  const NOW = new Date(2026, 10, 20, 12, 0, 0);

  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['Date'] });
    vi.setSystemTime(NOW);
    vi.mocked(api.listAPIKeys).mockReset();
    vi.mocked(api.createAPIKey).mockReset();
    vi.mocked(api.listAPIKeys).mockResolvedValue([]);
    vi.mocked(api.createAPIKey).mockResolvedValue({
      id: 'k3',
      name: 'Riddler',
      token: 'abk_synthetic',
      scopes: [],
      created_at: NOW.toISOString(),
    });
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  async function openDialog() {
    render(<APIKeysTab />);
    fireEvent.click(await screen.findByRole('button', { name: /create api key/i }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(within(dialog).getAllByRole('textbox')[0], { target: { value: 'Riddler' } });
    return dialog;
  }

  async function chooseCustom(dialog: HTMLElement) {
    fireEvent.mouseDown(within(dialog).getByRole('combobox'));
    fireEvent.click(await screen.findByRole('option', { name: 'Custom date' }));
    return within(dialog).getByLabelText('Expiry date') as HTMLInputElement;
  }

  it('bounds the picker from tomorrow to the three-year anniversary', async () => {
    const dialog = await openDialog();
    const input = await chooseCustom(dialog);
    expect(input).toHaveAttribute('type', 'date');
    expect(input).toHaveAttribute('min', '2026-11-21');
    expect(input).toHaveAttribute('max', '2029-11-20');
    expect(within(dialog).getByText(/up to 3 years from today \(2029-11-20\)/)).toBeInTheDocument();
  });

  it('sends the anniversary as expires_in_days 1096 and previews it first', async () => {
    const dialog = await openDialog();
    const input = await chooseCustom(dialog);
    const create = within(dialog).getByRole('button', { name: /^create$/i });
    expect(create).toBeDisabled();
    fireEvent.change(input, { target: { value: '2029-11-20' } });
    const preview = within(dialog).getByTestId('api-key-expiry-preview');
    expect(preview).toHaveTextContent(
      `Expires ${new Date(NOW.getTime() + 1096 * 24 * HOUR).toLocaleString()}`
    );
    expect(preview).toHaveAttribute('aria-live', 'polite');
    expect(create).toBeEnabled();
    fireEvent.click(create);
    await waitFor(() => expect(api.createAPIKey).toHaveBeenCalledTimes(1));
    expect(api.createAPIKey).toHaveBeenCalledWith({
      name: 'Riddler',
      scopes: [],
      expires_in_days: 1096,
    });
  });

  it('sends tomorrow as one day', async () => {
    const dialog = await openDialog();
    fireEvent.change(await chooseCustom(dialog), { target: { value: '2026-11-21' } });
    fireEvent.click(within(dialog).getByRole('button', { name: /^create$/i }));
    await waitFor(() => expect(api.createAPIKey).toHaveBeenCalledTimes(1));
    expect(vi.mocked(api.createAPIKey).mock.calls[0][0].expires_in_days).toBe(1);
  });

  it('refuses a typed date past three years or not in the future', async () => {
    const dialog = await openDialog();
    const input = await chooseCustom(dialog);
    const create = within(dialog).getByRole('button', { name: /^create$/i });
    for (const value of ['2029-11-21', '2026-11-20', '2025-01-01']) {
      fireEvent.change(input, { target: { value } });
      expect(create).toBeDisabled();
      expect(
        within(dialog).getByText(/Pick a date from 2026-11-21 to 2029-11-20/)
      ).toBeInTheDocument();
    }
    fireEvent.click(create);
    expect(api.createAPIKey).not.toHaveBeenCalled();
  });

  it('previews a preset and still sends it as expires_in_days', async () => {
    const dialog = await openDialog();
    expect(within(dialog).getByTestId('api-key-expiry-preview')).toHaveTextContent(
      `Expires ${new Date(NOW.getTime() + 90 * 24 * HOUR).toLocaleString()}`
    );
    fireEvent.click(within(dialog).getByRole('button', { name: /^create$/i }));
    await waitFor(() => expect(api.createAPIKey).toHaveBeenCalledTimes(1));
    expect(vi.mocked(api.createAPIKey).mock.calls[0][0]).toEqual({
      name: 'Riddler',
      scopes: [],
      expires_in_days: 90,
    });
  });
});

describe('APIKeysTab key types', () => {
  beforeEach(() => {
    vi.mocked(api.listAPIKeys).mockReset();
    vi.mocked(api.createAPIKey).mockReset();
    vi.mocked(api.getBlockedKeyKinds).mockReset();
    vi.mocked(api.setKeyKindBlocked).mockReset();
  });
  afterEach(() => vi.restoreAllMocks());

  it('says expired, not active, for a key that ran out, and offers no actions on it', async () => {
    vi.mocked(api.listAPIKeys).mockResolvedValue([
      key({ status: 'active', expires_at: new Date(Date.now() - HOUR).toISOString() }),
    ]);
    render(<APIKeysTab />);
    fireEvent.click(await screen.findByLabelText('Show expired and revoked (1)'));
    expect(await screen.findByText('expired')).toBeInTheDocument();
    expect(screen.queryByText('active')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('Revoke permanently')).not.toBeInTheDocument();
  });

  it('hides expired and revoked keys until asked, and has no switch when there are none', async () => {
    const past = new Date(Date.now() - HOUR).toISOString();
    vi.mocked(api.listAPIKeys).mockResolvedValue([
      key({ id: 'k1', name: 'Batcave' }),
      key({ id: 'k2', name: 'Riddler', status: 'expired', expires_at: past }),
      key({ id: 'k3', name: 'Joker', status: 'revoked' }),
      key({ id: 'k4', name: 'Alfred', status: 'inactive' }),
    ]);
    const { unmount } = render(<APIKeysTab />);
    expect(await screen.findByText('Batcave')).toBeInTheDocument();
    expect(screen.getByText('Alfred')).toBeInTheDocument();
    expect(screen.queryByText('Riddler')).not.toBeInTheDocument();
    expect(screen.queryByText('Joker')).not.toBeInTheDocument();
    fireEvent.click(screen.getByLabelText('Show expired and revoked (2)'));
    expect(screen.getByText('Riddler')).toBeInTheDocument();
    expect(screen.getByText('Joker')).toBeInTheDocument();
    unmount();

    vi.mocked(api.listAPIKeys).mockResolvedValue([key({ name: 'Batcave' })]);
    render(<APIKeysTab />);
    expect(await screen.findByText('Batcave')).toBeInTheDocument();
    expect(screen.queryByLabelText(/Show expired/)).not.toBeInTheDocument();
  });

  it('makes an AI key when an AI preset is picked', async () => {
    vi.mocked(api.listAPIKeys).mockResolvedValue([]);
    vi.mocked(api.createAPIKey).mockResolvedValue({
      id: 'k1',
      name: 'n',
      token: 't',
      scopes: [],
      created_at: '',
    });
    render(<APIKeysTab />);
    fireEvent.click(await screen.findByRole('button', { name: /create api key/i }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText(/^name/i), { target: { value: 'n' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'AI, read only' }));
    fireEvent.click(within(dialog).getByRole('button', { name: /^create$/i }));
    await waitFor(() =>
      expect(api.createAPIKey).toHaveBeenCalledWith(expect.objectContaining({ kind: 'ai' }))
    );
  });

  it('blocks a whole type under All Keys, after asking', async () => {
    vi.mocked(api.listAPIKeys).mockResolvedValue([]);
    vi.mocked(api.getBlockedKeyKinds).mockResolvedValue({
      personal: false,
      ai: false,
      bootstrap: false,
      startup: false,
      imported: false,
    });
    vi.mocked(api.setKeyKindBlocked).mockResolvedValue();
    const confirm = vi.spyOn(window, 'confirm').mockReturnValueOnce(false).mockReturnValue(true);
    render(<APIKeysTab />);
    expect(api.getBlockedKeyKinds).not.toHaveBeenCalled();
    fireEvent.click(await screen.findByLabelText('All Keys'));
    const startup = await screen.findByLabelText('Start-up read-only (mcr_)');
    fireEvent.click(startup);
    expect(api.setKeyKindBlocked).not.toHaveBeenCalled();
    fireEvent.click(startup);
    await waitFor(() => expect(startup).toBeChecked());
    expect(api.setKeyKindBlocked).toHaveBeenCalledWith('startup', true);
    expect(confirm).toHaveBeenCalledTimes(2);
  });

  it('shows no switches to someone who may not read them', async () => {
    vi.mocked(api.listAPIKeys).mockResolvedValue([]);
    vi.mocked(api.getBlockedKeyKinds).mockRejectedValue(new Error('403'));
    render(<APIKeysTab />);
    fireEvent.click(await screen.findByLabelText('All Keys'));
    await waitFor(() => expect(api.getBlockedKeyKinds).toHaveBeenCalled());
    expect(screen.queryByText('Block every key of a type')).not.toBeInTheDocument();
  });
});
