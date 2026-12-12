// file: web/src/components/layout/UserMenu.tsx
// version: 1.0.6
// guid: a1b2c3d4-e5f6-7890-abcd-ef1234567890
// last-edited: 2026-12-12

import { useAuth } from '../../contexts/AuthContext';
import { toShellAuth } from '../../modules/books/layout/legacyAuth';
import * as api from '../../services/api';
import { UserMenuFrame } from './UserMenuFrame';

/**
 * Hands the frame an error whose message is the text alone, so the dialog shows what core said,
 * e.g. a 422's first field message. The shell frame now shows a failed save's message (errorMessage),
 * not `String(e)`, so this is redundant there; it stays until F9-03 deletes this file.
 */
function messageOnly(e: unknown): Error {
  const out = new Error(e instanceof Error && e.message ? e.message : String(e));
  out.name = '';
  return out;
}

/** The user menu bound to the legacy auth context and the web API; F9-03 re-points importers to the shell and deletes this file. */
export function UserMenu() {
  const auth = useAuth();
  return (
    <UserMenuFrame
      auth={toShellAuth(auth)}
      // The frame no longer assumes a minimum (core owns it, and it is
      // configurable); this binding keeps the 8 it always checked, core's
      // default, until F9-03 moves ABO onto the shell's UserMenu.
      minPasswordLength={8}
      onSaveProfile={(email) =>
        api.updateMe({ email }).catch((e: unknown) => {
          throw messageOnly(e);
        })
      }
      onChangePassword={(current, next) =>
        api.changePassword({ current_password: current, new_password: next }).catch((e: unknown) => {
          throw messageOnly(e);
        })
      }
    />
  );
}
