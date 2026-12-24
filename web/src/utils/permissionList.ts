// file: web/src/utils/permissionList.ts
// guid: 4ae829ee-6ebb-4969-a55a-1511e34f8dde

/**
 * The administrator's scope. Core's checker lets its holder do everything, but
 * by rule: /me lists core:admin alone and not the scopes it implies
 * (core/internal/authz Compile), so looking a scope up in the list is not enough.
 */
const CORE_ADMIN = 'core:admin';

/** Whether a user whose /me lists `held` passes the server's check for `permission`. */
export function listGrants(held: readonly string[] | undefined, permission: string): boolean {
  return held !== undefined && (held.includes(CORE_ADMIN) || held.includes(permission));
}
