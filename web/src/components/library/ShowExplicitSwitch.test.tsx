// file: web/src/components/library/ShowExplicitSwitch.test.tsx
// guid: decf3363-c2f6-47fd-9ce4-57952169d220

import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';

vi.mock('../../services/bookAudience', () => ({
  getContentPreferences: vi.fn(),
  putContentPreferences: vi.fn(),
}));

import { getContentPreferences, putContentPreferences } from '../../services/bookAudience';
import { ShowExplicitSwitch } from './ShowExplicitSwitch';

const mockGet = vi.mocked(getContentPreferences);
const mockPut = vi.mocked(putContentPreferences);

describe('ShowExplicitSwitch', () => {
  beforeEach(() => {
    mockGet.mockReset();
    mockPut.mockReset();
  });

  it('renders nothing for the owner, who sees every book', async () => {
    mockGet.mockResolvedValue({
      show_explicit: false,
      explicit_allowed: false,
      sees_everything: true,
    });
    const { container } = render(<ShowExplicitSwitch />);
    await waitFor(() => expect(mockGet).toHaveBeenCalled());
    expect(container).toBeEmptyDOMElement();
  });

  it('renders nothing for a user the owner has not allowed explicit content', async () => {
    mockGet.mockResolvedValue({
      show_explicit: true,
      explicit_allowed: false,
      sees_everything: false,
    });
    const { container } = render(<ShowExplicitSwitch />);
    await waitFor(() => expect(mockGet).toHaveBeenCalled());
    expect(container).toBeEmptyDOMElement();
  });

  it('turns explicit content back on for an allowed user and reloads the list', async () => {
    mockGet.mockResolvedValue({
      show_explicit: false,
      explicit_allowed: true,
      sees_everything: false,
    });
    mockPut.mockResolvedValue({
      show_explicit: true,
      explicit_allowed: true,
      sees_everything: false,
    });
    const onChanged = vi.fn();
    render(<ShowExplicitSwitch onChanged={onChanged} />);
    const sw = await screen.findByRole('switch', { name: /show explicit content/i });
    expect(sw).not.toBeChecked();
    await userEvent.click(sw);
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(mockPut).toHaveBeenCalledWith(true);
    expect(screen.getByRole('switch', { name: /show explicit content/i })).toBeChecked();
  });
});
