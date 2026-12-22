// file: web/src/components/inbox/ShowMore.tsx
// guid: 66926dbb-9f71-49be-bcee-efef9b515c47

import { Button } from '@mui/material';

/** Loads the next cards in place; nothing when there are none. */
export function ShowMore({ left, busy, onMore }: { left: number; busy?: boolean; onMore: () => void }) {
  if (left <= 0) return null;
  return (
    <Button onClick={onMore} disabled={busy} sx={{ alignSelf: 'flex-start' }}>
      Show more ({left.toLocaleString()} left)
    </Button>
  );
}
