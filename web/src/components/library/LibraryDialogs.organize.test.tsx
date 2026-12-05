// file: web/src/components/library/LibraryDialogs.organize.test.tsx
// version: 1.0.0
// guid: 5c9e2d84-1b7a-4f36-a0d5-72e8b4c1f9a3
// last-edited: 2026-12-04

// Renaming files after a write needs library.organize on top of
// library.edit_metadata, and the server refuses the request without it. The two
// "save to files" dialogs therefore do not offer the "Organize files after
// write" option to a caller who lacks it.

import { describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';

const organize = vi.hoisted(() => ({ allowed: true }));
vi.mock('../../hooks/useCanOrganizeLibrary', () => ({
  useCanOrganizeLibrary: () => organize.allowed,
}));
vi.mock('../common/ServerFileBrowser', () => ({ ServerFileBrowser: () => null }));
vi.mock('./PurgeSoftDeletedDialog', () => ({ PurgeSoftDeletedDialog: () => null }));

import { LibraryDialogs } from './LibraryDialogs';

const noop = () => {};

const props = (open: 'bulk' | 'all', rename: boolean) =>
  ({
    bulkWriteBackDialogOpen: open === 'bulk',
    bulkSaveAllDialogOpen: open === 'all',
    bulkWriteBackRename: rename,
    bulkSaveAllRename: rename,
    canOrganize: organize.allowed,
    handleCloseBulkWriteBackDialog: noop,
    handleCloseBulkSaveAllDialog: noop,
    setBulkWriteBackRename: noop,
    setBulkSaveAllRename: noop,
    bulkSaveAllEstimate: null,
    newImportPath: '',
    addPathGate: { blocked: false, refuse: () => false, notice: null },
    selectedAudiobooks: [],
    availableTags: [],
    importFilePaths: [],
    importFilePath: '',
    deleteOptions: { softDelete: false, blockHash: false },
    manualImportPath: '',
    importPaths: [],
    bulkOrganizeProgress: { results: [] },
  }) as unknown as Parameters<typeof LibraryDialogs>[0];

describe.each(['bulk', 'all'] as const)('save-to-files dialog: %s', (which) => {
  it('offers the organize option to a caller who may organize', () => {
    organize.allowed = true;
    render(<LibraryDialogs {...props(which, true)} />);
    const box = screen.getByRole('checkbox', { name: 'Organize files after write' });
    expect(box).toBeEnabled();
    expect(box).toBeChecked();
  });

  it('disables it, unchecked, for a caller who may not, even if the flag was left on', () => {
    organize.allowed = false;
    render(<LibraryDialogs {...props(which, true)} />);
    const box = screen.getByRole('checkbox', {
      name: /Organize files after write \(requires the organize permission\)/,
    });
    expect(box).toBeDisabled();
    expect(box).not.toBeChecked();
  });
});
