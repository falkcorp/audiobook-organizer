// file: web/src/utils/metadataSources.ts
// guid: 9a4e6d12-5b73-4c08-a1f9-3e7d0b2c8a64

import {
  createInstance,
  putInstance,
  type IntegrationInstance,
  type InstanceChange,
} from '../services/coreIntegrations';

/**
 * The metadata-source list the Settings page edits, and the translation to and
 * from the metadata integration instances (/api/core/v1/integrations/metadata/
 * instances) that hold it since the F7-09 flip. HEAD kept the list in the
 * `metadata_sources` config key; PUT /api/v1/config no longer accepts it, and
 * refuses the API keys it carried (R12).
 *
 * Credentials are write-only. An instance says which of its secret fields hold
 * a value (`secrets_set`) and never the value, so the page holds only what the
 * user typed. The page names a source's key `apiKey` whatever the adapter calls
 * it; credentialField maps it to the instance field (google-books api_key,
 * hardcover api_token).
 */
export interface UiMetadataSource {
  id: string;
  name: string;
  enabled: boolean;
  priority: number;
  requiresAuth: boolean;
  /** What the user typed this session: never a saved value. */
  credentials: { [key: string]: string };
  /** Credential names (page names) the server holds a value for. */
  savedCredentials: string[];
  /** Saved credentials the user staged for deletion on the next save. */
  clearCredentials: string[];
  /** The instance as the server last answered it; absent for a source with none yet. */
  instance?: IntegrationInstance;
}

/** Sources whose API key the page always offers a field for. */
export const AUTH_SOURCES = ['google-books', 'hardcover'];

/** The page's credential name. */
export const PAGE_CREDENTIAL = 'apiKey';

/** The instance's secret field behind the page's `apiKey` for source id. */
export function credentialField(id: string): string {
  return id === 'hardcover' ? 'api_token' : 'api_key';
}

const source = (
  id: string,
  name: string,
  enabled: boolean,
  priority: number,
  requiresAuth: boolean
): UiMetadataSource => ({
  id,
  name,
  enabled,
  priority,
  requiresAuth,
  credentials: {},
  savedCredentials: [],
  clearCredentials: [],
});

/** The list a fresh install starts from, in priority order. */
export const defaultMetadataSources = (): UiMetadataSource[] => [
  source('audible', 'Audible', true, 1, false),
  source('openlibrary', 'Open Library', true, 2, false),
  source('audnexus', 'Audnexus', true, 3, false),
  source('google-books', 'Google Books', false, 4, true),
  source('hardcover', 'Hardcover', false, 5, true),
];

/** The page's list from the metadata instances, by priority; the defaults when there are none. */
export function uiSourcesFromInstances(
  instances: readonly IntegrationInstance[] | undefined
): UiMetadataSource[] {
  if (!instances || instances.length === 0) return defaultMetadataSources();
  return [...instances]
    .sort((a, b) => a.priority - b.priority || a.id.localeCompare(b.id))
    .map((inst) => ({
      id: inst.id,
      name: inst.name || inst.id,
      enabled: inst.enabled,
      priority: inst.priority,
      requiresAuth: AUTH_SOURCES.includes(inst.id),
      credentials: {},
      savedCredentials: inst.secrets_set?.[credentialField(inst.id)] ? [PAGE_CREDENTIAL] : [],
      clearCredentials: [],
      instance: inst,
    }));
}

/** The instance change the page's source asks for; null when nothing differs. */
export function sourceChange(s: UiMetadataSource): InstanceChange | null {
  const field = credentialField(s.id);
  const typed = s.credentials[PAGE_CREDENTIAL] ?? '';
  const clear = s.clearCredentials.includes(PAGE_CREDENTIAL) && typed === '';
  const inst = s.instance;
  const change: InstanceChange = {};
  if (!inst || inst.name !== s.name) change.name = s.name;
  if (!inst || inst.enabled !== s.enabled) change.enabled = s.enabled;
  if (!inst || inst.priority !== s.priority) change.priority = s.priority;
  if (typed !== '') change.secrets = { [field]: typed };
  if (clear) change.clearSecrets = [field];
  return inst && Object.keys(change).length === 0 ? null : change;
}

/** One source the save could not write, with the server's reason. */
export interface SourceSaveFailure {
  id: string;
  message: string;
}

/**
 * Writes the page's list: each changed source with its instance's PUT, a
 * source with no instance yet with a POST (adapter books.<id>), an unchanged
 * one not at all. Sources are written one by one in list order (at most a
 * handful); a refusal of one does not stop the rest. Resolves to the list as
 * the server now has it (the unsaved sources keep what the user typed) and the
 * failures.
 */
export async function saveMetadataSources(
  sources: readonly UiMetadataSource[]
): Promise<{ sources: UiMetadataSource[]; failures: SourceSaveFailure[] }> {
  const out: UiMetadataSource[] = [];
  const failures: SourceSaveFailure[] = [];
  for (const s of sources) {
    const change = sourceChange(s);
    if (!change) {
      out.push(s);
      continue;
    }
    try {
      const inst = s.instance
        ? await putInstance(s.instance, change)
        : await createInstance('metadata', {
            id: s.id,
            adapter: `books.${s.id}`,
            name: s.name,
            enabled: s.enabled,
            priority: s.priority,
            local: false,
            secrets: change.secrets,
          });
      out.push(uiSourcesFromInstances([inst])[0]);
    } catch (e) {
      failures.push({ id: s.id, message: e instanceof Error ? e.message : String(e) });
      out.push(s);
    }
  }
  return { sources: out, failures };
}

/** True when the source has a credential that is saved and not staged for deletion. */
export function hasSavedCredential(s: UiMetadataSource, name: string): boolean {
  return s.savedCredentials.includes(name) && !s.clearCredentials.includes(name);
}
