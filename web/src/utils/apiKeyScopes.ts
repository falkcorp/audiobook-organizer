// file: web/src/utils/apiKeyScopes.ts
// guid: 419c95ab-174a-4847-a490-cb280bf9db09

// The scopes the API-key picker offers: HEAD's atom names, the vocabulary of the
// books key route (POST /api/v1/auth/api-keys). That route validates each name
// against the atom table and mints the key's core scopes from it, ambient ones
// (core:self, books:reading, ...) included. It refuses a core name such as
// books:view, so these are deliberately NOT generated/permissions.ts's
// API_KEY_SCOPES (core names, for core's native routes, which the SPA no longer
// calls for keys: see apiKeysRoute.guard.test.ts).
//
// The permission-literal rule (07 section 7.18) allows a permission string only in
// src/generated, and the generated file speaks core's vocabulary only (cmd/permsgen
// pins that), so this one declaration carries the rule's exception, with its reason.
// The exception is one eslint-disable-next-line, so the list is one line: a literal
// added anywhere else in this file is still linted.
// apiKeyScopes.test.ts pins the list, order included, to HEAD's picker.
//
// The last entry is the remote fingerprint worker API only: give a worker key that scope alone.

// eslint-disable-next-line no-restricted-syntax -- HEAD's atom names for the books key route; see the file comment.
export const API_KEY_ATOM_SCOPES: readonly string[] = ['library.view', 'library.edit_metadata', 'library.delete', 'library.organize', 'scan.trigger', 'integrations.manage', 'users.manage', 'settings.manage', 'playlists.create', 'requests.create', 'requests.approve', 'fingerprint.worker'];

/**
 * Starting points for a key an AI app uses (docs/mcp.md). They fill the picker, which can
 * still be changed. TestMCP_KeyPresets holds the first two to the tools they open:
 * a key with library.view alone changes nothing over MCP, marks included.
 */
export interface AIKeyPreset {
  label: string;
  /** What an app with the key may do, for a person choosing one. */
  does: string;
  scopes: readonly string[];
  /** The switches (services/aiAccess) the key is for. */
  groups: readonly string[];
}

export const AI_KEY_PRESETS: readonly AIKeyPreset[] = [
  // eslint-disable-next-line no-restricted-syntax -- the same atom names as above.
  { label: 'AI, read only', does: 'Only look things up', scopes: ['library.view'], groups: ['read'] },
  // eslint-disable-next-line no-restricted-syntax -- the same atom names as above.
  { label: 'AI, playlists', does: 'Also mark books and make playlists', scopes: ['library.view', 'playlists.create'], groups: ['read', 'mine', 'playlists'] },
  // eslint-disable-next-line no-restricted-syntax -- the same atom names as above.
  { label: 'AI, editor', does: 'Also edit and import books', scopes: ['library.view', 'playlists.create', 'library.edit_metadata', 'scan.trigger'], groups: ['read', 'mine', 'playlists', 'edits', 'imports'] },
];

/** The presets a person may use: those whose every switch their role offers. */
export function aiKeyChoices(offered: readonly string[]): AIKeyPreset[] {
  return AI_KEY_PRESETS.filter((p) => p.groups.every((g) => offered.includes(g)));
}
