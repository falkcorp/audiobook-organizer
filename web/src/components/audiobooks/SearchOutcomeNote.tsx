// file: web/src/components/audiobooks/SearchOutcomeNote.tsx
// guid: ba935c6a-afc8-4c31-9987-47dbe43ad49e

import { Button, Stack, Typography } from '@mui/material';

/** What a finished search asked, for the note under the search fields. */
export interface SearchOutcome {
  /** The title typed, "" when the box was empty. */
  query: string;
  /** The author the results were held to, "" for none. */
  author: string;
  /** The series the server asked instead of the title, if it did. */
  searchedSeries?: string;
  /** The search was the "any author" one. */
  anyAuthor: boolean;
}

interface SearchOutcomeNoteProps {
  outcome: SearchOutcome | null;
  resultCount: number;
  onAnyAuthor: () => void;
}

/**
 * Says what a search answered when that is not simply the title typed: the
 * series was asked instead, or nothing was found by this author. The per-book
 * search keeps only the book's own author's results, so an empty list offers
 * the others.
 */
export function SearchOutcomeNote({ outcome, resultCount, onAnyAuthor }: SearchOutcomeNoteProps) {
  if (!outcome) return null;
  const { query, author, searchedSeries, anyAuthor } = outcome;
  if (resultCount > 0) {
    if (!searchedSeries) return null;
    return (
      <Typography variant="body2" sx={{ mb: 1, color: 'text.secondary' }}>
        {query
          ? `Nothing matched "${query}", so these are from the series "${searchedSeries}". Check the title before applying it.`
          : `Results for the series "${searchedSeries}".`}
      </Typography>
    );
  }
  const asked = query || searchedSeries;
  const what = asked ? ` for "${asked}"` : '';
  const by = author && !anyAuthor ? ` by ${author}` : '';
  return (
    <Stack spacing={1} sx={{ py: 4, alignItems: 'center' }}>
      <Typography sx={{ color: 'text.secondary', textAlign: 'center' }}>
        No results found{what}
        {by}. Try a different title or the series name, or paste an Audible ASIN (e.g. B0XXXXXXXXX).
      </Typography>
      {asked && !anyAuthor && (
        <Button size="small" onClick={onAnyAuthor}>
          Show results by any author
        </Button>
      )}
    </Stack>
  );
}
