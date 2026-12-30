// file: core/web/packages/ui-kit/src/components/contextMenu/ContextMenu.tsx
// guid: 3cc3410f-71fa-4937-957d-ca3fc0e2a5f4
//
// The right-click menu for rows that aren't books (a job in Activity, an
// author, a series, a user). The row's page builds the items from the handlers
// its buttons already call, so the menu adds a second way in, never a second
// implementation of a verb. Book rows use BookRowMenu instead.

import type { ReactNode } from 'react';
import { Link as RouterLink } from 'react-router';
import { Divider, ListItemIcon, ListItemText, ListSubheader, Menu, MenuItem } from '@mui/material';
import type { ContextMenuControl } from './useContextMenu';
import { ContextMenuHint } from './ContextMenuHint';

export interface ContextMenuItem {
  key: string;
  label: string;
  /** A second line, e.g. what the verb does. */
  secondary?: string;
  icon?: ReactNode;
  onClick?: () => void;
  /** An in-app route: renders a real link, so middle-click works too. */
  to?: string;
  /** With `to`: open it in a new tab. */
  newTab?: boolean;
  danger?: boolean;
  disabled?: boolean;
  /** Draw a divider above this item. */
  dividerBefore?: boolean;
}

export function ContextMenu({
  control,
  items,
  heading,
}: {
  control: Pick<ContextMenuControl<unknown>, 'menuProps' | 'close'>;
  items: readonly ContextMenuItem[];
  /** A line above the items saying what they act on, when that isn't the one row clicked. */
  heading?: string;
}) {
  const { close } = control;
  return (
    <Menu
      {...control.menuProps}
      onClick={(e) => e.stopPropagation()}
      onContextMenu={(e) => e.stopPropagation()}
    >
      {heading && (
        <ListSubheader role="presentation" sx={{ lineHeight: 2.5, bgcolor: 'transparent' }}>
          {heading}
        </ListSubheader>
      )}
      {items.flatMap((it) => {
        const color = it.danger ? { color: 'error.main' } : undefined;
        const body = [
          it.icon ? (
            <ListItemIcon key="i" sx={color}>
              {it.icon}
            </ListItemIcon>
          ) : null,
          <ListItemText key="t" secondary={it.secondary}>
            {it.label}
          </ListItemText>,
        ];
        const item = it.to ? (
          <MenuItem
            key={it.key}
            component={RouterLink}
            to={it.to}
            {...(it.newTab ? { target: '_blank', rel: 'noopener' } : {})}
            disabled={it.disabled}
            onClick={close}
            sx={color}
          >
            {body}
          </MenuItem>
        ) : (
          <MenuItem
            key={it.key}
            disabled={it.disabled}
            sx={color}
            onClick={() => {
              close();
              it.onClick?.();
            }}
          >
            {body}
          </MenuItem>
        );
        return it.dividerBefore ? [<Divider key={`${it.key}-div`} />, item] : [item];
      })}
      <ContextMenuHint />
    </Menu>
  );
}
