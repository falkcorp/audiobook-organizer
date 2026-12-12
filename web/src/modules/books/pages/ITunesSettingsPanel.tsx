// file: web/src/modules/books/pages/ITunesSettingsPanel.tsx
// guid: 8eb409e1-a459-4fa2-8b32-650bd1ad9e2d

// The iTunes Import tab.

import { ITunesImport } from '../../../components/settings/ITunesImport';
import { ITunesTransfer } from '../../../components/settings/ITunesTransfer';

export function ITunesSettingsPanel() {
  return (
    <>
      <ITunesImport />
      <ITunesTransfer />
    </>
  );
}
