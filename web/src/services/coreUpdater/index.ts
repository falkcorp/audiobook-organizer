// file: web/src/services/coreUpdater/index.ts
// guid: 0f54884e-2956-4484-b207-a90e6b8aa7ca

// Public surface of the core updater client (F8-04b SPA pre-slice).
// Settings' update panel (components/settings/AutoUpdateSection.tsx) uses it since
// the F8-04b flip deleted HEAD's legacy update routes.

export {
  DEFAULT_TIMEOUT_MS,
  MAX_RETRY_AFTER_MS,
  UPDATER_APPLY_PATH,
  UPDATER_CHECK_PATH,
  UPDATER_PATH,
  UPDATER_ROLLBACK_PATH,
  createUpdaterClient,
  parseRetryAfterMs,
} from './client';
export type { UpdaterClient, UpdaterClientOptions } from './client';
export * from './types';
