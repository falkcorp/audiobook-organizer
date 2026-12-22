// file: web/src/components/inbox/NeedsYou.tsx
// guid: 3aa4def1-4c06-4d95-97d8-2fb496fa1b94

import { Alert } from '@mui/material';
import type { ReactNode } from 'react';

/**
 * The line at the top of every queue card: why this needs the owner. It says
 * why nothing settled it automatically, not what the evidence is (the "Why
 * this match" and "Why this pair" lists below it do that). Owner, 2026-12-20:
 * a card must always say why it is there.
 */
export function NeedsYou({ warn, children }: { warn?: boolean; children: ReactNode }) {
  return (
    <Alert
      severity={warn ? 'warning' : 'info'}
      variant="outlined"
      data-testid="needs-you"
      sx={{ mb: 1, py: 0 }}
    >
      {children}
    </Alert>
  );
}
