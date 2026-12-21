// file: web/src/components/audiobooks/ShareBooksDialog.test.tsx
// guid: 98cde6c6-0ca7-45df-b4bd-a81fde39970b

import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import { ShareBooksDialog } from './ShareBooksDialog';
import { listAdminUsers } from '../../services/coreIdentity';

vi.mock('../../services/coreIdentity', () => ({ listAdminUsers: vi.fn() }));

const users = [
  { id: 'a', username: 'alpha', email: '', status: 'active', roles: ['viewer'] },
  { id: 'b', username: 'beta', email: '', status: 'active', roles: ['viewer'] },
  { id: 'o', username: 'owner', email: '', status: 'active', roles: ['admin'] },
  { id: 's', username: '_system', email: '', status: 'system', roles: [] },
];

describe('ShareBooksDialog', () => {
  it('pre-ticks the shares of a single book and saves only the difference', async () => {
    vi.mocked(listAdminUsers).mockResolvedValue(users);
    const onApply = vi.fn();
    render(
      <ShareBooksDialog
        open
        bookCount={1}
        currentShares={['a']}
        onClose={() => {}}
        onApply={onApply}
      />
    );
    const alpha = await screen.findByRole('checkbox', { name: 'alpha' });
    expect(alpha).toBeChecked();
    expect(screen.queryByText('owner')).toBeNull();
    expect(screen.queryByText('_system')).toBeNull();
    await userEvent.click(alpha);
    await userEvent.click(screen.getByRole('checkbox', { name: 'beta' }));
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() =>
      expect(onApply).toHaveBeenCalledWith('Sharing', { share_with: ['b'], unshare_with: ['a'] })
    );
  });

  it('adds or removes the ticked people on every book of a selection', async () => {
    vi.mocked(listAdminUsers).mockResolvedValue(users);
    const onApply = vi.fn();
    render(<ShareBooksDialog open bookCount={3} onClose={() => {}} onApply={onApply} />);
    await userEvent.click(await screen.findByRole('checkbox', { name: 'beta' }));
    await userEvent.click(screen.getByRole('button', { name: 'Stop sharing' }));
    expect(onApply).toHaveBeenCalledWith('Stop sharing', { unshare_with: ['b'] });
  });
});
