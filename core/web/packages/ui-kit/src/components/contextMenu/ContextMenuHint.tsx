// file: core/web/packages/ui-kit/src/components/contextMenu/ContextMenuHint.tsx
// guid: 47bc7e2d-39e4-45cb-ba28-2547067d3b9f
//
// The last line of every right-click menu: how to get the browser's own menu
// back. Without it the takeover is a trap for anyone who wanted "Inspect" or
// "Save image as".

import { Divider, Typography } from '@mui/material';

export function ContextMenuHint() {
  return [
    <Divider key="ctx-hint-divider" />,
    <Typography
      key="ctx-hint"
      component="li"
      role="presentation"
      variant="caption"
      color="text.secondary"
      sx={{ display: 'block', px: 2, py: 0.5, userSelect: 'none' }}
    >
      Shift+right-click for the browser menu
    </Typography>,
  ];
}
