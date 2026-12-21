// file: web/src/components/review/lanes/useMetadataKeys.ts
// guid: ef66a8ba-1c59-4ccd-91f9-14d463d1b7f3
//
// Keyboard for the Metadata lane. The Dupes lane has had j/k/a/b/d/m since it
// was built; Metadata, the lane with by far the most rows, had none, so every
// verdict was a mouse trip (docs/plans/2026-12-21-review-and-library-usability.md
// §4.1 item 6).
//
// Covers the ungrouped rows. Grouped cards (several books sharing one
// candidate) are decided together with their own buttons.

import { useCallback, useEffect, useState } from 'react';
import type { CandidateResult } from '../../../services/api';
import type { MetadataAction } from '../reviewActions';
import { isRowActionable, type RowState } from '../spine/rowState';
import { isKeyboardShortcutSuppressed } from './useDupesLane';

/** Rendered by the shortcut help overlay. Kept beside the handler that implements them. */
export const METADATA_SHORTCUTS = [
  { keys: 'j / k', action: 'Move to the next / previous book' },
  { keys: 'a', action: 'Apply the match' },
  { keys: 'r', action: 'Reject the match (no match when there is none)' },
  { keys: 's', action: 'Skip for now' },
  { keys: 'x', action: 'Select / deselect the book' },
  { keys: 'Enter', action: 'Expand / collapse the book' },
  { keys: '/', action: 'Search metadata yourself' },
  { keys: 'Shift+R', action: 'Retry the automatic search' },
  { keys: 'o', action: "Open the book's page" },
  { keys: '?', action: 'Toggle this shortcut help' },
] as const;

export interface MetadataKeysOptions {
  /** Listen only while the lane is on screen. */
  active: boolean;
  rows: CandidateResult[];
  rowState: (id: string) => RowState | undefined;
  onAction: (action: MetadataAction) => void;
  onToggleExpand: (id: string) => void;
  onToggleSelect: (id: string) => void;
  onManualSearch?: (id: string) => void;
  onRetrySearch?: (id: string) => void;
  onOpenBook: (id: string) => void;
}

export function useMetadataKeys({
  active,
  rows,
  rowState,
  onAction,
  onToggleExpand,
  onToggleSelect,
  onManualSearch,
  onRetrySearch,
  onOpenBook,
}: MetadataKeysOptions) {
  const [focusedId, setFocusedId] = useState<string | null>(null);
  const [helpOpen, setHelpOpen] = useState(false);

  // Focus is by id, not index, so a refresh that reorders or removes rows
  // never moves the ring onto a different book. A focused book that left the
  // page is treated as "nothing focused" and j starts from the top.
  const index = focusedId ? rows.findIndex((r) => r.book.id === focusedId) : -1;

  const moveTo = useCallback((id: string | undefined) => {
    if (!id) return;
    setFocusedId(id);
    document
      .querySelector(`[data-book-row="${CSS.escape(id)}"]`)
      ?.scrollIntoView?.({ block: 'nearest' });
  }, []);

  useEffect(() => {
    if (!active) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.metaKey || event.ctrlKey || event.altKey) return;
      if (event.key === '?' && helpOpen) {
        event.preventDefault();
        setHelpOpen(false);
        return;
      }
      if (isKeyboardShortcutSuppressed()) return;
      if (event.key === '?') {
        event.preventDefault();
        setHelpOpen(true);
        return;
      }
      if (rows.length === 0) return;

      if (event.key === 'j') {
        event.preventDefault();
        moveTo(rows[Math.min(index + 1, rows.length - 1)]?.book.id);
        return;
      }
      if (event.key === 'k') {
        event.preventDefault();
        moveTo(rows[Math.max(index - 1, 0)]?.book.id);
        return;
      }

      const focused = index >= 0 ? rows[index] : undefined;
      if (!focused) return;
      const id = focused.book.id;
      const actionable = isRowActionable(rowState(id));

      switch (event.key) {
        case 'Enter':
          event.preventDefault();
          onToggleExpand(id);
          return;
        case 'x':
          if (!actionable) return;
          event.preventDefault();
          onToggleSelect(id);
          return;
        case 'o':
          event.preventDefault();
          onOpenBook(id);
          return;
        case '/':
          if (!onManualSearch) return;
          event.preventDefault();
          onManualSearch(id);
          return;
        case 'R':
          if (!onRetrySearch) return;
          event.preventDefault();
          onRetrySearch(id);
          return;
        case 'a':
          // Apply needs a candidate; a no-candidate row has nothing to send.
          if (!actionable || !focused.candidate) return;
          event.preventDefault();
          onAction({ lane: 'metadata', type: 'apply', id });
          moveTo(rows[index + 1]?.book.id);
          return;
        case 'r':
          if (!actionable) return;
          event.preventDefault();
          onAction({ lane: 'metadata', type: 'reject', id });
          moveTo(rows[index + 1]?.book.id);
          return;
        case 's':
          if (!actionable) return;
          event.preventDefault();
          onAction({ lane: 'metadata', type: 'skip', id });
          moveTo(rows[index + 1]?.book.id);
          return;
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [
    active,
    rows,
    index,
    helpOpen,
    rowState,
    onAction,
    onToggleExpand,
    onToggleSelect,
    onManualSearch,
    onRetrySearch,
    onOpenBook,
    moveTo,
  ]);

  return { focusedId: index >= 0 ? focusedId : null, helpOpen, setHelpOpen };
}
