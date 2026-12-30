// file: web/src/modules/books/pages/ReadingHistoryRowAction.test.tsx
// guid: d86f1b27-3a5e-4c90-8b1d-7e4f0a9c2653

import { describe, expect, it } from 'vitest';
import { render, screen } from '@testing-library/react';
import type { MergeableUser } from '../../../components/users/userAccountParts';
import { ReadingHistoryRowAction } from './ReadingHistoryRowAction';

const bruce: MergeableUser = { id: 'u/1', username: 'bruce', status: 'active', roles: ['viewer'] };
const show = (user: MergeableUser) =>
  render(<ReadingHistoryRowAction user={user} users={[user]} onDone={() => {}} />);

describe('ReadingHistoryRowAction', () => {
  it("links to that account's own history", () => {
    show(bruce);
    expect(
      screen
        .getByRole('link', { name: 'Download the reading history of bruce' })
        .getAttribute('href')
    ).toMatch(/^\/api\/v1\/users\/u%2F1\/reading-history\?.*format=csv/);
  });

  it('is hidden for the system account and one merged away', () => {
    show({ ...bruce, username: '_system' });
    show({ ...bruce, merged_into_user_id: 'u2' });
    expect(screen.queryByRole('link')).toBeNull();
  });
});
