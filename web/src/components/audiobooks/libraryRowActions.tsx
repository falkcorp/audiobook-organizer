// file: web/src/components/audiobooks/libraryRowActions.tsx
// guid: 7741503d-2be2-4f73-baea-72b060e11876
//
// The Library's own per-book items (Edit, Manage Versions, Fetch Metadata,
// Parse with AI, Delete), as extras for the shared BookRowMenu, so the grid
// card and the list row show one ⋮ menu with the same items, plus the shared
// ones (open, manual search, retry search, no match, copy path/id) that the
// Library menus never had.

import {
  Edit as EditIcon,
  Delete as DeleteIcon,
  Compare as CompareIcon,
  CloudDownload as CloudDownloadIcon,
  Psychology as PsychologyIcon,
} from '@mui/icons-material';
import type { Audiobook } from '../../types';
import type { BookRowExtraItem } from '../common/BookRowMenu';

export interface LibraryRowHandlers {
  onEdit?: (audiobook: Audiobook) => void;
  onDelete?: (audiobook: Audiobook) => void;
  onVersionManage?: (audiobook: Audiobook) => void;
  onFetchMetadata?: (audiobook: Audiobook) => void;
  onParseWithAI?: (audiobook: Audiobook) => void;
}

export function libraryRowExtras(audiobook: Audiobook, h: LibraryRowHandlers): BookRowExtraItem[] {
  const items: BookRowExtraItem[] = [];
  if (h.onEdit) {
    items.push({ key: 'edit', label: 'Edit', icon: <EditIcon fontSize="small" />, section: 'top', onClick: () => h.onEdit!(audiobook) });
  }
  if (h.onVersionManage) {
    items.push({ key: 'versions', label: 'Manage Versions', icon: <CompareIcon fontSize="small" />, section: 'top', onClick: () => h.onVersionManage!(audiobook) });
  }
  if (h.onFetchMetadata) {
    items.push({ key: 'fetch', label: 'Fetch Metadata', icon: <CloudDownloadIcon fontSize="small" />, section: 'top', onClick: () => h.onFetchMetadata!(audiobook) });
  }
  if (h.onParseWithAI) {
    items.push({ key: 'ai', label: 'Parse with AI', icon: <PsychologyIcon fontSize="small" />, section: 'top', onClick: () => h.onParseWithAI!(audiobook) });
  }
  if (h.onDelete) {
    items.push({ key: 'delete', label: 'Delete', icon: <DeleteIcon fontSize="small" />, danger: true, onClick: () => h.onDelete!(audiobook) });
  }
  return items;
}
