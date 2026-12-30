// file: web/src/modules/books/pages/usersExtensions.ts
// guid: e73281ee-1acf-44a2-97ff-487f2056da96

// F9-04 slice 4: books' contribution to the Users page (07 §7.11 userPageExtensions). When
// web resolves @mediacore/shell F9-03 types this as UserPageExtensions and the shell lazy-loads it.

import type { UsersPageExtensions } from '../../../components/users/usersExtensions';
import { ExplicitAccessPanel } from './ExplicitAccessPanel';
import { GuestPhoneKeysPanel } from './GuestPhoneKeysPanel';
import { ReadingHistoryRowAction } from './ReadingHistoryRowAction';
import { UserMergesPanel } from './UserMerge';
import { UserMergeRowAction } from './UserMergeRowAction';

export const booksUsersExtensions: UsersPageExtensions = {
  rowActions: [ReadingHistoryRowAction, UserMergeRowAction],
  panels: [UserMergesPanel, ExplicitAccessPanel, GuestPhoneKeysPanel],
};
