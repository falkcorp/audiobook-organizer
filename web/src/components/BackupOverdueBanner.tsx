// file: web/src/components/BackupOverdueBanner.tsx
// guid: a0d963f4-f0e6-443e-901c-8bfcab0a267d

import { useEffect, useState } from 'react';
import { Link as RouterLink } from 'react-router';
import { Alert, Box, Button } from '@mui/material';
import { BOOKS_PERMISSIONS } from '../generated/permissions';
import { useHasPermission } from '../hooks/useLibraryPermission';
import { settingsPanelPath } from '../lib/pagePaths';
import * as api from '../services/api';

/** The health token core sets when no scheduled backup has succeeded for over a day (core/kernel/health_backup_age.go). */
const BACKUP_OVERDUE = 'backup_overdue';
const POLL_MS = 10 * 60 * 1000;

/**
 * Whether the server says the daily backup is overdue. Only an admin may read
 * the system status, so nobody else asks. A failed read keeps the last answer:
 * a restart must not blink the warning away.
 */
function useBackupOverdue(): boolean {
  const mayRead = useHasPermission(BOOKS_PERMISSIONS.SETTINGS_MANAGE);
  const [overdue, setOverdue] = useState(false);

  useEffect(() => {
    if (!mayRead) return;
    let stopped = false;
    const check = async () => {
      try {
        const status = await api.getSystemStatus();
        if (!stopped) setOverdue(status.degraded?.includes(BACKUP_OVERDUE) ?? false);
      } catch {
        // Keep the last answer until the next poll.
      }
    };
    void check();
    const timer = setInterval(() => void check(), POLL_MS);
    return () => {
      stopped = true;
      clearInterval(timer);
    };
  }, [mayRead]);

  return mayRead && overdue;
}

/**
 * Warns an admin on every page while the newest successful database backup is
 * too old. It cannot be dismissed: it goes away when a backup succeeds.
 * `settingsLink` is off in the phone app, which has no settings page.
 */
export function BackupOverdueBanner({ settingsLink = true }: { settingsLink?: boolean }) {
  if (!useBackupOverdue()) return null;

  return (
    <Box sx={{ mb: 2 }}>
      <Alert
        severity="warning"
        action={
          settingsLink ? (
            <Button color="inherit" size="small" component={RouterLink} to={settingsPanelPath('library')}>
              Backups
            </Button>
          ) : undefined
        }
      >
        No full database backup has succeeded for over a day.
      </Alert>
    </Box>
  );
}
