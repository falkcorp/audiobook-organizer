// file: web/src/components/profile/AIAccessSection.test.tsx
// guid: b33e9547-8afe-4eb5-8c17-fefca7e58857

import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import userEvent from '@testing-library/user-event';
import * as service from '../../services/aiAccess';
import { AIAccessSection } from './AIAccessSection';

vi.mock('../../services/aiAccess', () => ({
  getAIAccess: vi.fn(),
  getAIEdits: vi.fn(),
  setAIAccess: vi.fn(),
}));
const api = vi.mocked(service);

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
    expect(screen.getByText(/claude mcp add/)).toHaveTextContent(
      `${window.location.origin}/api/v1/mcp`
    );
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

  it('says when the server is off or the choices were lost', async () => {
    api.getAIAccess.mockResolvedValue(access({ enabled: false, unreadable: true }));
    render(<AIAccessSection />);
    expect(await screen.findByText(/does not let AI apps connect yet/)).toBeInTheDocument();
    expect(screen.getByText(/could not be read/)).toBeInTheDocument();
    expect(screen.queryByText(/claude mcp add/)).not.toBeInTheDocument();
  });
});
