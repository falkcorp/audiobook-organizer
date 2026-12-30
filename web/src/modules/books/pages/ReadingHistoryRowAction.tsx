// file: web/src/modules/books/pages/ReadingHistoryRowAction.tsx
// guid: 2f8f5a0e-0b44-4b0c-a3a7-6a1d5d6f0c31

import { IconButton, Tooltip } from '@mui/material';
import { Download as DownloadIcon } from '@mui/icons-material';
import type { UserRowActionProps } from '../../../components/users/usersExtensions';
import { isSystemAccount } from '../../../components/users/userAccountParts';
import { ALL_READ_STATUSES, readingHistoryUrl } from '../../../services/readingHistory';

/** Downloads another account's reading history; the server records who read it. */
export function ReadingHistoryRowAction({ user }: UserRowActionProps) {
  if (isSystemAccount(user) || user.merged_into_user_id) return null;
  return (
    <Tooltip title="Download reading history (CSV)">
      <IconButton
        size="small"
        component="a"
        href={readingHistoryUrl({ format: 'csv', status: ALL_READ_STATUSES, userId: user.id })}
        download
        aria-label={`Download the reading history of ${user.username}`}
      >
        <DownloadIcon fontSize="small" />
      </IconButton>
    </Tooltip>
  );
}
