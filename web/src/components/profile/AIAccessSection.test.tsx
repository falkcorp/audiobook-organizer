// file: web/src/components/profile/AIAccessSection.test.tsx
// guid: b33e9547-8afe-4eb5-8c17-fefca7e58857

import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import userEvent from '@testing-library/user-event';
import * as service from '../../services/aiAccess';
import { createAPIKey } from '../../services/api';
import { AI_KEY_PRESETS } from '../../utils/apiKeyScopes';
import { AIAccessSection } from './AIAccessSection';

vi.mock('../../services/aiAccess', () => ({
  getAIAccess: vi.fn(),
  getAIEdits: vi.fn(),
  setAIAccess: vi.fn(),
}));
vi.mock('../../services/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../services/api')>()),
  createAPIKey: vi.fn(),
}));
const api = vi.mocked(service);
const createKey = vi.mocked(createAPIKey);

const access = (over: Partial<service.AIAccess> = {}): service.AIAccess => ({
  enabled: true,
  path: '/api/v1/mcp',
  groups: [
    { id: 'read', on: true },
    { id: 'edits', on: false },
  ],
  ...over,
});

describe('AIAccessSection', () => {
  beforeEach(() => {
    vi.resetAllMocks();
    api.getAIEdits.mockResolvedValue([]);
  });

  it('shows only the offered groups and saves one switch', async () => {
    api.getAIAccess.mockResolvedValue(access());
    api.setAIAccess.mockResolvedValue(
      access({
        groups: [
          { id: 'read', on: true },
          { id: 'edits', on: true },
        ],
      })
    );
    render(<AIAccessSection />);
    const edits = await screen.findByRole('switch', { name: 'Edit book details' });
    expect(edits).not.toBeChecked();
    expect(screen.getAllByRole('switch')).toHaveLength(2);
    await userEvent.click(edits);
    expect(api.setAIAccess).toHaveBeenCalledWith({ edits: true });
    await waitFor(() => expect(edits).toBeChecked());
  });

  it('keeps the switch where it was when saving fails', async () => {
    api.getAIAccess.mockResolvedValue(access());
    api.setAIAccess.mockRejectedValue(new Error('no luck'));
    render(<AIAccessSection />);
    const read = await screen.findByRole('switch', { name: 'Look things up' });
    await userEvent.click(read);
    expect(await screen.findByText('no luck')).toBeInTheDocument();
    expect(read).toBeChecked();
  });

  it('lists the edits AI apps made, each with its book', async () => {
    api.getAIAccess.mockResolvedValue(access());
    api.getAIEdits.mockResolvedValue([
      { at: '2026-12-30T05:00:00Z', book_id: 'b1', title: 'Dune', what: 'Changed title' },
    ]);
    render(
      <MemoryRouter>
        <AIAccessSection />
      </MemoryRouter>
    );
    expect(await screen.findByRole('link', { name: 'Dune' })).toHaveAttribute(
      'href',
      expect.stringContaining('b1')
    );
    expect(screen.getByText(/Changed title/)).toBeInTheDocument();
  });

  it('makes a key on request and shows the command with it', async () => {
    const user = userEvent.setup();
    const all = ['read', 'mine', 'playlists', 'edits', 'imports'];
    api.getAIAccess.mockResolvedValue(
      access({ groups: all.map((id) => ({ id, on: id !== 'edits' })) })
    );
    createKey.mockResolvedValue({
      id: 'k',
      name: 'n',
      token: 'abk_secret',
      scopes: [],
      created_at: '2026-12-31T12:00:00Z',
      expires_at: '2027-12-31T12:00:00Z',
    });
    const made = vi.fn();
    render(<AIAccessSection onKeyMade={made} />);
    await user.click(await screen.findByRole('combobox', { name: 'The app may' }));
    await user.click(screen.getByRole('option', { name: 'Also edit and import books' }));
    expect(screen.getByText(/switched off above/)).toBeInTheDocument();
    expect(createKey).not.toHaveBeenCalled();
    await user.click(screen.getByRole('button', { name: 'Make the command' }));
    const command = `claude mcp add --scope user --transport http audiobooks ${window.location.origin}/api/v1/mcp --header "Authorization: Bearer abk_secret"`;
    expect(await screen.findByText(command)).toBeInTheDocument();
    expect(createKey).toHaveBeenCalledTimes(1);
    expect(createKey.mock.calls[0][0]).toMatchObject({
      name: expect.stringMatching(/^AI, editor, \d{4}-\d{2}-\d{2}$/),
      scopes: AI_KEY_PRESETS[2].scopes,
      expires_in_days: 365,
      kind: 'ai',
    });
    expect(made).toHaveBeenCalledTimes(1);
    const write = vi.spyOn(navigator.clipboard, 'writeText');
    await user.click(screen.getByRole('button', { name: 'Copy the command' }));
    expect(write).toHaveBeenCalledWith(command);
  });

  it('offers only what the role allows, and shows why a key could not be made', async () => {
    api.getAIAccess.mockResolvedValue(access());
    createKey.mockRejectedValue(new Error('no key for you'));
    render(<AIAccessSection />);
    await userEvent.click(await screen.findByRole('combobox', { name: 'The app may' }));
    expect(screen.getAllByRole('option')).toHaveLength(1);
    await userEvent.click(screen.getByRole('option', { name: 'Only look things up' }));
    await userEvent.click(screen.getByRole('button', { name: 'Make the command' }));
    expect(await screen.findByText('no key for you')).toBeInTheDocument();
    expect(screen.queryByText(/claude mcp add/)).not.toBeInTheDocument();
  });

  it('makes no key at an address a key cannot pass', async () => {
    api.getAIAccess.mockResolvedValue(access({ behind_sign_in: true }));
    render(<AIAccessSection />);
    expect(await screen.findByText(/address you use at home/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Make the command' })).not.toBeInTheDocument();
  });

  it('says when the server is off or the choices were lost', async () => {
    api.getAIAccess.mockResolvedValue(access({ enabled: false, unreadable: true }));
    render(<AIAccessSection />);
    expect(await screen.findByText(/does not let AI apps connect yet/)).toBeInTheDocument();
    expect(screen.getByText(/could not be read/)).toBeInTheDocument();
    expect(screen.queryByText('Connect Claude Code')).not.toBeInTheDocument();
  });
});
