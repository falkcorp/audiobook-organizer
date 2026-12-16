// file: web/src/components/layout/TopBar.tsx
// guid: 5e6f7a8b-9c0d-1e2f-3a4b-5c6d7e8f9a0b

import { useNavigate } from 'react-router';
import { IconButton, Tooltip } from '@mui/material';
import SettingsIcon from '@mui/icons-material/Settings';
import { coreEventsConnection } from '../../modules/books/layout/connection';
import { LibrarySearch } from '../../modules/books/layout/LibrarySearch';
import { OperationsIndicator } from './OperationsIndicator';
import { TopBarFrame } from '@mediacore/shell';
import { UserMenu } from './UserMenu';
import { pagePaths } from '../../lib/pagePaths';

interface TopBarProps {
  onMenuClick: () => void;
  drawerWidth: number;
}

/** The top bar bound to the audiobook title, library search, operations indicator, settings and user menu; F9-03 re-points importers to the shell and deletes this file. */
export function TopBar({ onMenuClick, drawerWidth }: TopBarProps) {
  const navigate = useNavigate();
  return (
    <TopBarFrame
      onMenuClick={onMenuClick}
      drawerWidth={drawerWidth}
      title="Audiobook Organizer"
      onTitleClick={() => navigate(pagePaths.dashboard)}
      connection={coreEventsConnection}
      center={<LibrarySearch />}
      actions={
        <>
          <OperationsIndicator />
          <Tooltip title="Settings">
            <IconButton
              color="inherit"
              aria-label="settings"
              onClick={() => navigate(pagePaths.settings)}
            >
              <SettingsIcon />
            </IconButton>
          </Tooltip>
        </>
      }
      account={<UserMenu />}
    />
  );
}
