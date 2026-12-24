// file: web/src/components/library/selectionActions.ts
// guid: 1bdd84fe-bb68-4677-9d1e-b6c1f1b2fdb0
//
// The Library's actions for the books you have selected, in one list. The
// floating selection bar and the right-click menu on a selected book both
// render it, so a verb added here is in both, under the same conditions.

import {
  LIBRARY_DELETE_PERMISSION,
  LIBRARY_ORGANIZE_PERMISSION,
  useHasPermission,
} from '../../hooks/useLibraryPermission';

export interface SelectionActionsInput {
  selectedCount: number;
  onBatchEditClick: () => void;
  onFetchReviewClick: () => void;
  onResumeReviewClick: () => void;
  onSearchMetadataClick: () => void;
  onSaveToFilesClick: () => void;
  onOrganizeSelectedClick: () => void;
  /** Why merge/combine is blocked for this selection (a running operation covers some of it), or null. */
  bookOpBlockedReason?: string | null;
  onLinkAsVersionsClick: () => void;
  onCombineIntoOneBookClick: () => void;
  onTagClick: () => void;
  onRateClick: () => void;
  onAddToPlaylistClick: () => void;
  onDeleteSelectedClick: () => void;
  onRestoreSelectedClick: () => void;
  batchRestoreInProgress: boolean;
  selectedHasActive: boolean;
  selectedHasDeleted: boolean;
  selectedHasImport: boolean;
}

export interface SelectionAction {
  key: string;
  label: string;
  onClick: () => void;
  /** Actions of one group sit together; a divider separates groups. */
  group: 'metadata' | 'files' | 'books' | 'trash';
  disabled?: boolean;
  /** Why it is disabled, when the selection alone doesn't make that obvious. */
  disabledReason?: string;
  /** What it does, for a verb whose name doesn't say. */
  hint?: string;
  color?: 'primary' | 'secondary' | 'success';
  danger?: boolean;
}

export function useSelectionActions(p: SelectionActionsInput): SelectionAction[] {
  // Trashing needs books:delete and restoring books:organize on the server.
  // Advisory: the actions are disabled with the reason instead of failing after
  // the click; the server still refuses a caller who lacks them.
  const mayDelete = useHasPermission(LIBRARY_DELETE_PERMISSION);
  const mayRestore = useHasPermission(LIBRARY_ORGANIZE_PERMISSION);
  const blocked = p.bookOpBlockedReason ?? undefined;
  const fewerThanTwo = p.selectedCount < 2;

  return [
    { key: 'edit', group: 'metadata', label: 'Batch Edit', onClick: p.onBatchEditClick },
    {
      key: 'fetch',
      group: 'metadata',
      label: 'Fetch Selected',
      onClick: p.onFetchReviewClick,
      disabled: fewerThanTwo,
      hint: 'Fetch metadata candidates for the selected books. Review shows them when they are ready.',
    },
    {
      key: 'review',
      group: 'metadata',
      label: 'Review',
      onClick: p.onResumeReviewClick,
      hint: 'Open the review page for books with metadata candidates waiting',
    },
    {
      key: 'search',
      group: 'metadata',
      label: 'Search Metadata',
      onClick: p.onSearchMetadataClick,
    },
    {
      key: 'save',
      group: 'files',
      label: 'Save to Files',
      onClick: p.onSaveToFilesClick,
      disabled: !p.selectedHasActive,
    },
    {
      key: 'organize',
      group: 'files',
      label: 'Organize Selected',
      onClick: p.onOrganizeSelectedClick,
      disabled: !p.selectedHasImport,
    },
    {
      key: 'link',
      group: 'books',
      label: 'Link as Versions',
      onClick: p.onLinkAsVersionsClick,
      disabled: fewerThanTwo || blocked !== undefined,
      disabledReason: blocked,
    },
    {
      key: 'combine',
      group: 'books',
      label: 'Combine into One Book',
      onClick: p.onCombineIntoOneBookClick,
      disabled: fewerThanTwo || blocked !== undefined,
      disabledReason: blocked,
      hint: 'Turn the selected single-file books into one multi-file book: all files move to the book you keep and the other entries are deleted',
    },
    { key: 'tag', group: 'books', label: 'Tag', onClick: p.onTagClick },
    { key: 'rate', group: 'books', label: 'Rate', onClick: p.onRateClick },
    {
      key: 'playlist',
      group: 'books',
      label: 'Add to Playlist',
      onClick: p.onAddToPlaylistClick,
    },
    {
      key: 'delete',
      group: 'trash',
      label: 'Delete Selected',
      onClick: p.onDeleteSelectedClick,
      disabled: !p.selectedHasActive || !mayDelete,
      disabledReason: mayDelete
        ? undefined
        : `You don't have permission to move books to the trash (${LIBRARY_DELETE_PERMISSION}).`,
      color: 'secondary',
      danger: true,
    },
    {
      key: 'restore',
      group: 'trash',
      label: p.batchRestoreInProgress ? 'Restoring...' : 'Restore Selected',
      onClick: p.onRestoreSelectedClick,
      disabled: !p.selectedHasDeleted || p.batchRestoreInProgress || !mayRestore,
      disabledReason: mayRestore
        ? undefined
        : `You don't have permission to restore books from the trash (${LIBRARY_ORGANIZE_PERMISSION}).`,
      color: 'success',
    },
  ];
}
