// file: web/src/components/library/ReadingHistoryDownload.tsx
// guid: 3876a0ea-a64d-4b08-a6a7-58aa87c9542a

import { useState } from 'react';
import { Button, Menu, MenuItem } from '@mui/material';
import { Download as DownloadIcon } from '@mui/icons-material';
import { readingHistoryUrl, type ReadingHistoryFormat } from '../../services/readingHistory';

const STATUS_TERM = /^\s*read_status:(finished|in_progress|abandoned|unstarted)\s*$/;

interface ReadingHistoryDownloadProps {
  /** The library's search box: the button shows while it lists one read status. */
  searchQuery: string;
}

/** Downloads the signed-in person's own reading history. */
export function ReadingHistoryDownload({ searchQuery }: ReadingHistoryDownloadProps) {
  const [anchor, setAnchor] = useState<HTMLElement | null>(null);
  const status = STATUS_TERM.exec(searchQuery)?.[1];
  if (!status) return null;
  const item = (format: ReadingHistoryFormat, label: string) => (
    <MenuItem
      component="a"
      href={readingHistoryUrl({ format, status })}
      download
      onClick={() => setAnchor(null)}
    >
      {label}
    </MenuItem>
  );
  return (
    <>
      <Button size="small" startIcon={<DownloadIcon />} onClick={(e) => setAnchor(e.currentTarget)}>
        Download reading history
      </Button>
      <Menu anchorEl={anchor} open={anchor !== null} onClose={() => setAnchor(null)}>
        {item('csv', 'Spreadsheet (CSV)')}
        {item('json', 'JSON')}
      </Menu>
    </>
  );
}
