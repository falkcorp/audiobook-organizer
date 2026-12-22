// file: web/src/components/inbox/MatchResults.tsx
// guid: 859ea336-5fd5-49cb-b547-f1fb0ffda31c

import { Alert, Button, Stack, Typography } from '@mui/material';
import type { MatchResult } from './useMatchApply';
import { useInboxNav } from './useInboxNav';

function stateText(r: MatchResult): string {
  switch (r.state) {
    case 'running':
      return 'applying…';
    case 'applied':
      return 'applied';
    case 'undone':
      return 'undone';
    case 'changed':
      return r.text ?? '';
    default:
      return `not applied: ${r.text ?? ''}`;
  }
}

/** What became of each match applied this visit, newest first, with Undo. */
export function MatchResults({ results, onUndo }: { results: MatchResult[]; onUndo: (id: string) => void }) {
  const nav = useInboxNav();
  if (results.length === 0) return null;
  return (
    <Stack spacing={0.75}>
      <Typography variant="overline" color="text.secondary">
        This session
      </Typography>
      {results.map((r) => (
        <Alert
          key={r.id}
          severity={
            r.state === 'applied' ? 'success' : r.state === 'running' || r.state === 'undone' ? 'info' : 'warning'
          }
          action={
            r.state === 'applied' ? (
              <Button
                color="inherit"
                size="small"
                onClick={(e) => {
                  e.stopPropagation();
                  onUndo(r.id);
                }}
              >
                Undo
              </Button>
            ) : undefined
          }
          onClick={() => nav.openBook(r.id)}
          sx={{ cursor: 'pointer' }}
        >
          <strong>{r.title}</strong>
          {' — '}
          {stateText(r)}
        </Alert>
      ))}
    </Stack>
  );
}
