// file: web/src/components/library/SelectionContextMenu.tsx
// guid: ae355d94-e664-4a31-85a9-53d1e1d7ee16
//
// Right-click on one of several selected books: the selection bar's actions,
// for all of the selected books, at the pointer.

import { ContextMenu, type ContextMenuItem } from '../common/contextMenu/ContextMenu';
import type { ContextMenuControl } from '../common/contextMenu/useContextMenu';
import { useSelectionActions, type SelectionActionsInput } from './selectionActions';

export interface SelectionContextMenuProps extends SelectionActionsInput {
  control: Pick<ContextMenuControl<unknown>, 'menuProps' | 'close'>;
  onClearSelection: () => void;
  /** Opens the owner's Visibility menu; left out for everyone else. */
  onVisibilityClick?: () => void;
}

export function SelectionContextMenu({
  control,
  onClearSelection,
  onVisibilityClick,
  ...input
}: SelectionContextMenuProps) {
  const actions = useSelectionActions(input);
  const items = actions.flatMap((a, i): ContextMenuItem[] => {
    const startsGroup = i > 0 && actions[i - 1].group !== a.group;
    const item: ContextMenuItem = {
      key: a.key,
      label: a.label,
      secondary: a.disabled ? a.disabledReason : undefined,
      onClick: a.onClick,
      disabled: a.disabled,
      danger: a.danger,
      dividerBefore: startsGroup,
    };
    return startsGroup && a.group === 'trash' && onVisibilityClick
      ? [{ key: 'visibility', label: 'Visibility…', onClick: onVisibilityClick }, item]
      : [item];
  });
  items.push({
    key: 'clear',
    label: 'Clear selection',
    onClick: onClearSelection,
    dividerBefore: true,
  });
  return (
    <ContextMenu
      control={control}
      items={items}
      heading={`${input.selectedCount} selected books`}
    />
  );
}
