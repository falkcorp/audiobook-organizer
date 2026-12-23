// file: web/src/components/inbox/SuggestionChips.tsx
// guid: d28285ce-115c-4f1b-af9f-c850d4c63644

import { Chip, Stack } from '@mui/material';
import { labelForAction, REVIEW_ACTIONS } from '../../lib/reviewPayload';

/**
 * One chip per suggestion the held folder groups carry, with its count: working
 * through one kind of decision at a time is much faster than a mixed list.
 * Tapping the chosen chip again shows everything.
 */
export function SuggestionChips(props: {
  counts?: Record<string, number>;
  value: string;
  onChange: (action: string) => void;
}) {
  const { counts = {}, value, onChange } = props;
  const known = REVIEW_ACTIONS.map((a) => a.value).filter((a) => (counts[a] ?? 0) > 0 || a === value);
  if (known.length < 2 && !value) return null;
  return (
    <Stack
      direction="row"
      spacing={0.5}
      useFlexGap
      role="group"
      aria-label="Suggestion"
      sx={{ flexWrap: 'wrap' }}
    >
      <Chip label="All" color={value ? 'default' : 'primary'} aria-pressed={!value} onClick={() => onChange('')} />
      {known.map((a) => (
        <Chip
          key={a}
          label={`${labelForAction(a)} (${(counts[a] ?? 0).toLocaleString()})`}
          color={value === a ? 'primary' : 'default'}
          aria-pressed={value === a}
          onClick={() => onChange(value === a ? '' : a)}
        />
      ))}
    </Stack>
  );
}
