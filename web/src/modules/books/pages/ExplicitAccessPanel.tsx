// file: web/src/modules/books/pages/ExplicitAccessPanel.tsx
// guid: 1873b7bc-dc79-49b0-b6d0-1fbcf868ba90

// Users page panel: which users may see explicit books. Owner's rule
// (2026-12-21): explicit books are hidden from everyone but admins unless the
// owner allows a user here; a user cannot allow themselves.

import { useEffect, useMemo, useState } from 'react';
import {
  Accordion,
  AccordionDetails,
  AccordionSummary,
  Alert,
  Box,
  FormControlLabel,
  Switch,
  Typography,
} from '@mui/material';
import { ExpandMore as ExpandMoreIcon } from '@mui/icons-material';
import type { UserPanelProps } from '../../../components/users/usersExtensions';
import { isSystemAccount } from '../../../components/users/userAccountParts';
import { getExplicitAllowed, setExplicitAllowed } from '../../../services/bookAudience';

export function ExplicitAccessPanel({ users, onNotice }: UserPanelProps) {
  const people = useMemo(
    () =>
      users.filter((u) => !isSystemAccount(u) && u.status === 'active' && !u.merged_into_user_id),
    [users]
  );
  if (people.length === 0) return null;
  return (
    // Collapsed by default, and its list mounted (and read) only when opened:
    // it repeats every username, which the table above already shows.
    <Accordion sx={{ mt: 3 }} slotProps={{ transition: { unmountOnExit: true } }}>
      <AccordionSummary expandIcon={<ExpandMoreIcon />}>
        <Typography variant="h6">Who may see explicit books</Typography>
      </AccordionSummary>
      <AccordionDetails>
        <ExplicitAccessList people={people} onNotice={onNotice} />
      </AccordionDetails>
    </Accordion>
  );
}

function ExplicitAccessList({
  people,
  onNotice,
}: {
  people: UserPanelProps['users'];
  onNotice: UserPanelProps['onNotice'];
}) {
  const [allowed, setAllowed] = useState<Record<string, boolean> | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let live = true;
    getExplicitAllowed(people.map((u) => u.id))
      .then((m) => {
        if (live) setAllowed(m);
      })
      .catch((err: unknown) => {
        if (live) setError(err instanceof Error ? err.message : String(err));
      });
    return () => {
      live = false;
    };
  }, [people]);

  const toggle = (id: string, username: string, on: boolean) => {
    setExplicitAllowed(id, on)
      .then(() => {
        setAllowed((m) => ({ ...(m ?? {}), [id]: on }));
        onNotice(`${username} ${on ? 'may now see' : 'no longer sees'} explicit books.`);
      })
      .catch((err: unknown) => setError(err instanceof Error ? err.message : String(err)));
  };

  return (
    <>
      <Typography variant="body2" color="text.secondary" sx={{ mb: 1 }}>
        Admins see every book. Everyone else sees explicit books only if you allow them here. Books
        you share with someone are visible to them either way.
      </Typography>
      {error && (
        <Alert severity="error" sx={{ mb: 1 }}>
          {error}
        </Alert>
      )}
      <Box sx={{ display: 'flex', flexDirection: 'column' }}>
        {people.map((u) => {
          const admin = (u.roles ?? []).includes('admin');
          return (
            <FormControlLabel
              key={u.id}
              control={
                <Switch
                  size="small"
                  checked={admin || !!allowed?.[u.id]}
                  disabled={admin || allowed === null}
                  onChange={(_, on) => toggle(u.id, u.username, on)}
                  slotProps={{ input: { 'aria-label': `Let ${u.username} see explicit books` } }}
                />
              }
              label={admin ? `${u.username} (admin, sees everything)` : u.username}
            />
          );
        })}
      </Box>
    </>
  );
}
