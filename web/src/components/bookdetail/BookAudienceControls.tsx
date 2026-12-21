// file: web/src/components/bookdetail/BookAudienceControls.tsx
// guid: 0532dc60-062e-4071-a9d6-9b2a5bccfda8

import { Chip, Stack } from '@mui/material';
import type { Audiobook } from '../../types';
import { useContentPreferences } from '../../hooks/useContentPreferences';
import { BookAudienceMenu } from '../audiobooks/BookAudienceMenu';

export interface BookAudienceControlsProps {
  book: Audiobook;
  onChanged: () => void;
}

/**
 * The book's visibility state and the owner's controls for it. Only the owner
 * (who sees every book) gets anything here: another user never reaches a book
 * hidden from them, and the explicit badge is the owner's bookkeeping.
 */
export const BookAudienceControls = ({ book, onChanged }: BookAudienceControlsProps) => {
  const { prefs } = useContentPreferences();
  if (!prefs?.sees_everything) return null;
  const explicitBy = book.explicit_set_by === 'owner' ? 'set by you' : 'from Audible';
  return (
    <Stack direction="row" spacing={1} sx={{ alignItems: 'center', flexWrap: 'wrap', mb: 2 }}>
      {book.hidden_from_others ? (
        <Chip size="small" color="warning" label="Hidden from others" />
      ) : (
        <Chip size="small" variant="outlined" label="Visible to others" />
      )}
      {book.explicit !== undefined && book.explicit !== null ? (
        <Chip
          size="small"
          color={book.explicit ? 'error' : 'default'}
          variant={book.explicit ? 'filled' : 'outlined'}
          label={`${book.explicit ? 'Explicit' : 'Not explicit'} (${explicitBy})`}
        />
      ) : null}
      {book.shared_with?.length ? (
        <Chip
          size="small"
          color="info"
          label={`Shared with ${book.shared_with.length} ${book.shared_with.length === 1 ? 'person' : 'people'}`}
        />
      ) : null}
      <BookAudienceMenu bookIds={[book.id]} onChanged={onChanged} sharedWith={book.shared_with} />
    </Stack>
  );
};
