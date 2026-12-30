// file: web/src/components/review/repairs/useRepairRowMenu.tsx
// guid: a32e4443-3916-43a9-af70-e482bdc7f371
//
// Right-click for one repairs row, the same in all three views: its book, its
// checkbox and (in the compact views) its details. An owner row's Apply is left
// out on purpose: it writes, so it stays behind its own labelled button.

import type { MouseEvent, ReactNode } from 'react';
import { ContextMenu, useContextMenu, type ContextMenuItem } from '@mediacore/ui-kit';
import CheckBoxIcon from '@mui/icons-material/CheckBox';
import CheckBoxOutlineBlankIcon from '@mui/icons-material/CheckBoxOutlineBlank';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import ExpandLessIcon from '@mui/icons-material/ExpandLess';
import ExpandMoreIcon from '@mui/icons-material/ExpandMore';
import LaunchIcon from '@mui/icons-material/Launch';
import OpenInNewIcon from '@mui/icons-material/OpenInNew';
import type { RepairRow } from '../../../services/api';
import { bookPath } from '../../../lib/pagePaths';
import { useToast } from '../../toast/ToastProvider';
import type { RepairsLane } from '../lanes/useRepairsLane';
import { canTickRow, isSkippedFilter } from './rowHelpers';

export function useRepairRowMenu(
  row: RepairRow,
  repairs: RepairsLane,
  details?: { expanded: boolean; toggle: () => void }
): { onContextMenu: (e: MouseEvent<HTMLElement>) => void; menu: ReactNode } {
  const ctl = useContextMenu();
  const { toast } = useToast();

  const copy = (text: string, what: string) =>
    void navigator.clipboard.writeText(text).then(
      () => toast(`Copied the ${what}.`, 'success'),
      () => toast(`Could not copy the ${what}.`, 'error')
    );

  const items = (): ContextMenuItem[] => {
    const out: ContextMenuItem[] = [];
    const bookId = row.book_ids[0];
    if (bookId) {
      const several = row.book_ids.length > 1;
      out.push(
        {
          key: 'open',
          label: several ? 'Open first book' : 'Open book',
          icon: <OpenInNewIcon fontSize="small" />,
          to: bookPath(bookId),
        },
        {
          key: 'open-tab',
          label: several ? 'Open first book in new tab' : 'Open in new tab',
          icon: <LaunchIcon fontSize="small" />,
          to: bookPath(bookId),
          newTab: true,
        }
      );
    }
    if (details) {
      out.push({
        key: 'details',
        label: details.expanded ? 'Hide details' : 'Show details',
        icon: details.expanded ? <ExpandLessIcon fontSize="small" /> : <ExpandMoreIcon fontSize="small" />,
        onClick: details.toggle,
      });
    }
    if (!isSkippedFilter(repairs.filter) && canTickRow(row, repairs)) {
      const ticked = repairs.selectedRowIds.has(row.row_id);
      out.push({
        key: 'select',
        label: ticked ? 'Deselect' : 'Select',
        icon: ticked ? <CheckBoxOutlineBlankIcon fontSize="small" /> : <CheckBoxIcon fontSize="small" />,
        onClick: () => repairs.toggleRow(row.row_id),
      });
    }
    if (row.title) {
      out.push({
        key: 'copy-title',
        label: 'Copy title',
        icon: <ContentCopyIcon fontSize="small" />,
        onClick: () => copy(row.title, 'title'),
        dividerBefore: out.length > 0,
      });
    }
    if (bookId) {
      out.push({
        key: 'copy-id',
        label: row.book_ids.length > 1 ? 'Copy book ids' : 'Copy book id',
        icon: <ContentCopyIcon fontSize="small" />,
        onClick: () => copy(row.book_ids.join('\n'), row.book_ids.length > 1 ? 'book ids' : 'book id'),
        dividerBefore: !row.title,
      });
    }
    return out;
  };

  return {
    onContextMenu: (e) => {
      if (row.title || row.book_ids.length > 0 || details) ctl.openAt(e);
    },
    menu: ctl.position ? <ContextMenu control={ctl} items={items()} /> : null,
  };
}
