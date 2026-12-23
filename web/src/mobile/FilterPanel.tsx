// file: web/src/mobile/FilterPanel.tsx
// guid: 9a5cc5aa-1384-4663-9016-7ee070d4b05c
//
// The phone queues' filter panel: one collapsed row ("Filters · 2 active")
// above the list, so the queue keeps the screen, and the same filters the
// desktop rail has one tap away. Reset puts every filter back to the screen's
// defaults.

import { useEffect, useState, type ReactNode } from 'react';
import {
  Accordion,
  AccordionDetails,
  AccordionSummary,
  Box,
  Button,
  Chip,
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import ExpandMoreIcon from '@mui/icons-material/ExpandMore';
import FilterListIcon from '@mui/icons-material/FilterList';

export function FilterPanel(props: { active: number; onReset: () => void; children: ReactNode }) {
  const { active, onReset, children } = props;
  const [open, setOpen] = useState(false);
  return (
    <Accordion
      disableGutters
      variant="outlined"
      expanded={open}
      onChange={(_, v) => setOpen(v)}
      slotProps={{ transition: { unmountOnExit: true } }}
      sx={{ borderRadius: 1, '&::before': { display: 'none' } }}
    >
      <AccordionSummary expandIcon={<ExpandMoreIcon />} aria-label="Filters" sx={{ minHeight: 44 }}>
        <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
          <FilterListIcon fontSize="small" color={active ? 'primary' : 'action'} />
          <Typography variant="body2">Filters</Typography>
          {active > 0 && <Chip size="small" color="primary" label={`${active} active`} />}
        </Stack>
      </AccordionSummary>
      <AccordionDetails>
        <Stack spacing={1.5}>
          {children}
          <Box>
            <Button size="small" disabled={active === 0} onClick={onReset}>
              Reset filters
            </Button>
          </Box>
        </Stack>
      </AccordionDetails>
    </Accordion>
  );
}

/** ChipChoice is a one-of chip row: tap a chip to pick it, tap it again to clear. */
export function ChipChoice<V extends string>(props: {
  label: string;
  value: V | '';
  options: Array<{ value: V; label: string }>;
  onChange: (v: V | '') => void;
}) {
  const { label, value, options, onChange } = props;
  return (
    <Box>
      <Typography variant="caption" color="text.secondary">
        {label}
      </Typography>
      <Stack direction="row" spacing={0.5} useFlexGap sx={{ flexWrap: 'wrap', mt: 0.5 }}>
        <Chip
          size="small"
          label="All"
          color={value === '' ? 'primary' : 'default'}
          onClick={() => onChange('')}
        />
        {options.map((o) => (
          <Chip
            key={o.value}
            size="small"
            label={o.label}
            color={value === o.value ? 'primary' : 'default'}
            onClick={() => onChange(value === o.value ? '' : o.value)}
          />
        ))}
      </Stack>
    </Box>
  );
}

/**
 * SearchBox commits its text after a short pause or on Enter, so typing a
 * title does not send one request per letter.
 */
export function SearchBox(props: {
  label: string;
  value: string;
  placeholder?: string;
  /** Commit only on Enter (a box that navigates away), not after a pause. */
  commitOnEnterOnly?: boolean;
  onChange: (v: string) => void;
}) {
  const { label, value, placeholder, commitOnEnterOnly, onChange } = props;
  const [text, setText] = useState(value);
  // A reset from outside (the panel's Reset) replaces what was typed.
  const [prev, setPrev] = useState(value);
  if (value !== prev) {
    setPrev(value);
    setText(value);
  }
  useEffect(() => {
    if (text === value || commitOnEnterOnly) return;
    const t = window.setTimeout(() => onChange(text), 500);
    return () => window.clearTimeout(t);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [text]);
  return (
    <TextField
      size="small"
      fullWidth
      label={label}
      placeholder={placeholder}
      value={text}
      onChange={(e) => setText(e.target.value)}
      onKeyDown={(e) => {
        if (e.key === 'Enter') onChange(text);
      }}
      slotProps={{ htmlInput: { enterKeyHint: 'search', 'aria-label': label } }}
    />
  );
}
