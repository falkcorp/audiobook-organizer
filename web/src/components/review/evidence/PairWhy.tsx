// file: web/src/components/review/evidence/PairWhy.tsx
// guid: c5e18a47-2b9d-4f63-8a0e-71d4b6f2c935

import { Alert, Box, Typography } from '@mui/material';
import type { DedupCandidate } from '../../../services/api';
import { explainPair } from './pairReason';

/**
 * Why a duplicate pair is in the queue and what to do with it, in sentences
 * built from the pair's own evidence (explainPair). Shown on every Dupes card,
 * phone and desktop, so the logic is visible without opening anything.
 */
export function PairWhy({ candidate }: { candidate: DedupCandidate }) {
  const { why, action, doubtful } = explainPair(candidate);
  return (
    <Box data-testid="pair-why" sx={{ my: 1 }}>
      <Typography variant="caption" color="text.secondary" component="div" sx={{ fontWeight: 600 }}>
        Why this pair
      </Typography>
      <Box component="ul" sx={{ m: 0, pl: 2.5 }}>
        {why.map((line) => (
          <Typography key={line} component="li" variant="body2">
            {line}
          </Typography>
        ))}
      </Box>
      {action && (
        <Alert severity={doubtful ? 'warning' : 'info'} sx={{ mt: 0.5, py: 0 }}>
          {action}
        </Alert>
      )}
    </Box>
  );
}
