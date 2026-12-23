// file: web/src/components/review/evidence/MatchWhy.tsx
// guid: 2f6d9b38-a51e-4c07-93d4-8e1b7c0a5f42

import { Alert, Box, Typography } from '@mui/material';
import type { CandidateResult } from '../../../services/api';
import { explainMatch } from '../../../mobile/applyQueue';

/**
 * Why a metadata match was picked and whether it is safe to apply, in
 * sentences built from the row's own evidence (explainMatch). Shown on the
 * phone Apply card and the desktop metadata rows.
 */
export function MatchWhy({ row, dropAuthors }: { row: CandidateResult; dropAuthors?: readonly number[] }) {
  const { why, action, caution } = explainMatch(row, dropAuthors);
  if (why.length === 0) return null;
  return (
    <Box data-testid="match-why" sx={{ mt: 1 }}>
      <Typography variant="caption" color="text.secondary" component="div" sx={{ fontWeight: 600 }}>
        Why this match
      </Typography>
      <Box component="ul" sx={{ m: 0, pl: 2.5 }}>
        {why.map((line) => (
          <Typography key={line} component="li" variant="body2">
            {line}
          </Typography>
        ))}
      </Box>
      <Alert severity={caution ? 'warning' : 'info'} sx={{ mt: 0.5, py: 0 }}>
        {action}
      </Alert>
    </Box>
  );
}
