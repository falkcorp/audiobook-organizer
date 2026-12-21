// file: web/src/components/review/spine/RowSearchActions.tsx
// guid: a725041a-cc7e-4235-be1f-a76d3cdba737
//
// The two ways out of a row the automatic match got wrong or never found:
//
// - Search manually: opens the Search Metadata dialog for this book, where the
//   title, author, narrator and series (or an ISBN/ASIN in the title box) can
//   be corrected, results filtered by provider, and one picked to apply.
// - Retry automatic search: queues the book's candidate fetch again with its
//   current title and author (the same op as the bar's bulk retry), clearing a
//   no-match mark first so the fetch does not skip it.
//
// Before these existed on the spine, both lived only as small icons in the
// rail's list, which the rail hides under its filter chips: a row reading "No
// candidates cached" had no visible way forward.

import { Button, IconButton, Stack, Tooltip } from '@mui/material';
import SearchIcon from '@mui/icons-material/Search';
import RefreshIcon from '@mui/icons-material/Refresh';
import type { SpineHandlers } from './CompareSpine';

const MANUAL_TIP =
  'Search the providers yourself: fix the title, author or series, or paste an ASIN/ISBN, then pick a result to apply.';
const RETRY_TIP =
  "Run the automatic search again with the book's current title and author. Runs in the background; new candidates show here when it finishes.";

export function RowSearchActions({
  bookId,
  title,
  handlers,
  compact = false,
}: {
  bookId: string;
  title: string;
  handlers: SpineHandlers;
  /** Icon buttons only, for rows that already show a candidate's actions. */
  compact?: boolean;
}) {
  const { onManualSearch, onRetrySearch } = handlers;
  if (!onManualSearch && !onRetrySearch) return null;
  const stop = (e: React.MouseEvent) => e.stopPropagation();

  if (compact) {
    return (
      <Stack direction="row" spacing={0} onClick={stop}>
        {onManualSearch && (
          <Tooltip title={MANUAL_TIP}>
            <IconButton
              size="small"
              aria-label={`Search metadata manually for ${title}`}
              data-testid="row-manual-search"
              onClick={() => onManualSearch(bookId)}
            >
              <SearchIcon fontSize="small" />
            </IconButton>
          </Tooltip>
        )}
        {onRetrySearch && (
          <Tooltip title={RETRY_TIP}>
            <IconButton
              size="small"
              aria-label={`Retry automatic search for ${title}`}
              data-testid="row-retry-search"
              onClick={() => onRetrySearch(bookId)}
            >
              <RefreshIcon fontSize="small" />
            </IconButton>
          </Tooltip>
        )}
      </Stack>
    );
  }

  return (
    <Stack direction="row" spacing={1} onClick={stop} sx={{ flexShrink: 0 }}>
      {onManualSearch && (
        <Tooltip title={MANUAL_TIP}>
          <Button
            size="small"
            variant="contained"
            startIcon={<SearchIcon />}
            aria-label={`Search manually for ${title}`}
            data-testid="row-manual-search"
            onClick={() => onManualSearch(bookId)}
          >
            Search manually
          </Button>
        </Tooltip>
      )}
      {onRetrySearch && (
        <Tooltip title={RETRY_TIP}>
          <Button
            size="small"
            variant="outlined"
            startIcon={<RefreshIcon />}
            aria-label={`Retry search for ${title}`}
            data-testid="row-retry-search"
            onClick={() => onRetrySearch(bookId)}
          >
            Retry search
          </Button>
        </Tooltip>
      )}
    </Stack>
  );
}
