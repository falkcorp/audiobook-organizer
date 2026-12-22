// file: web/src/components/inbox/RepairCard.tsx
// guid: 35f800d6-a84b-4b03-b58e-ac83abbd23d8

import { Link as RouterLink } from 'react-router';
import { Button, Card, CardActions, CardContent, Typography } from '@mui/material';
import type { RepairFixer } from '../../services/api';
import { pagePaths, withQuery } from '../../lib/pagePaths';
import { NeedsYou } from './NeedsYou';

/**
 * A library fix whose trial finished with rows to apply. It only opens the
 * Repairs view: the rows are what has to be read before anything is applied.
 */
export function RepairCard({ fixer }: { fixer: RepairFixer }) {
  const n = (fixer.last_completed_plan ?? fixer.last_plan)?.applicable;
  const changes = n === undefined ? 'changes' : `${n.toLocaleString()} change${n === 1 ? '' : 's'}`;
  return (
    <Card variant="outlined" data-testid={`repair-card-${fixer.id}`}>
      <CardContent sx={{ pb: 1 }}>
        <NeedsYou>
          A trial run found {changes} to make and changed nothing. Read them and approve the ones you want.
        </NeedsYou>
        <Typography variant="body1">{fixer.title}</Typography>
        <Typography variant="body2" color="text.secondary">
          {fixer.summary || fixer.description}
        </Typography>
      </CardContent>
      <CardActions>
        <Button
          variant="contained"
          component={RouterLink}
          to={withQuery(pagePaths.review, `lane=repairs&fixer=${encodeURIComponent(fixer.id)}`)}
        >
          Open in Repairs
        </Button>
      </CardActions>
    </Card>
  );
}
