// file: web/src/components/BatchToolbar.tsx
// guid: 5e6f7a8b-9c0d-1e2f-3a4b5c6d7e8f9a0b

import { Fragment, type ReactNode } from 'react';
import { Button, Chip, Box, IconButton, Stack, Tooltip } from '@mui/material';
import CloseIcon from '@mui/icons-material/Close';
import { useSelectionActions, type SelectionActionsInput } from './library/selectionActions';

export interface BatchToolbarProps extends SelectionActionsInput {
  onClearSelection: () => void;
  /** Extra controls before Delete (the owner's Visibility menu). */
  extraActions?: ReactNode;
}

const divider = <Box sx={{ borderLeft: 1, borderColor: 'divider', height: 24 }} />;

/** The selection's actions as a row of buttons. Renders nothing with no books selected. */
export const BatchToolbar = ({ onClearSelection, extraActions, ...input }: BatchToolbarProps) => {
  const actions = useSelectionActions(input);
  if (input.selectedCount === 0) {
    return null;
  }

  return (
    <Stack
      direction="row"
      role="toolbar"
      aria-label="Actions for the selected books"
      useFlexGap
      spacing={1}
      sx={{
        alignItems: 'center',
        // A narrow screen scrolls the buttons sideways: wrapped, they would
        // cover most of the list.
        flexWrap: { xs: 'nowrap', md: 'wrap' },
        overflowX: { xs: 'auto', md: 'visible' },
        '& > *': { flexShrink: 0 },
      }}
    >
      <Chip label={`${input.selectedCount} selected`} size="small" color="primary" />
      {actions.map((a, i) => (
        <Fragment key={a.key}>
          {a.group === 'trash' && actions[i - 1].group !== 'trash' && extraActions}
          {i > 0 && actions[i - 1].group !== a.group && divider}
          {/* A disabled MUI Button has pointer-events: none, so neither a title
              attribute on it nor a Tooltip around it ever sees the pointer; the
              Tooltip wraps a span that does. */}
          <Tooltip describeChild title={(a.disabled && a.disabledReason) || ''}>
            <span>
              <Button
                size="small"
                variant="outlined"
                color={a.color ?? 'primary'}
                onClick={a.onClick}
                disabled={a.disabled}
                title={a.hint}
              >
                {a.label}
              </Button>
            </span>
          </Tooltip>
        </Fragment>
      ))}
      <Tooltip title="Clear selection">
        <IconButton size="small" aria-label="Clear selection" onClick={onClearSelection}>
          <CloseIcon fontSize="small" />
        </IconButton>
      </Tooltip>
    </Stack>
  );
};
