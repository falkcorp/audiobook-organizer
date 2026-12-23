// file: web/src/components/inbox/ReplaceAuthors.tsx
// guid: e9e14b5d-7f0c-4183-8e73-be96ead28d0e

import { Checkbox, FormControlLabel } from '@mui/material';
import type { CandidateResult } from '../../services/api';
import { replaceableAuthors } from '../../mobile/applyQueue';

/**
 * One box per current author an apply would keep beside the match's author.
 * Never ticked to start with: a likely narrator can also be a real co-author.
 */
export function ReplaceAuthors(props: {
  row: CandidateResult;
  chosen: readonly number[];
  disabled?: boolean;
  onChange: (authorIds: number[]) => void;
}) {
  const { row, chosen, disabled, onChange } = props;
  return (
    <>
      {replaceableAuthors(row).map((a) => (
        <FormControlLabel
          key={a.id}
          sx={{ display: 'flex', mt: 0.5 }}
          onClick={(e) => e.stopPropagation()}
          control={
            <Checkbox
              checked={chosen.includes(a.id)}
              disabled={disabled}
              onChange={(e) =>
                onChange(e.target.checked ? [...chosen, a.id] : chosen.filter((id) => id !== a.id))
              }
            />
          }
          label={`Replace author ${a.name}${a.narrator ? ' (usually a narrator)' : ''} with ${row.candidate?.author}`}
        />
      ))}
    </>
  );
}
