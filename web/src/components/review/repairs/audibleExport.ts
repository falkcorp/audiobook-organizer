// file: web/src/components/review/repairs/audibleExport.ts
// guid: 61e45465-9501-4aab-8e55-05555dc5f991

/**
 * Reads an Audible library export for the read-status import. The file is a
 * JSON list of titles, or an object holding it under `items`. Every title is
 * cut down to the fields the import reads (arsItem in
 * internal/plugins/maintenance/audible_read_status_match.go), which keeps the
 * request under the server's JSON body limit and sends nothing else from the
 * account.
 */

type Raw = Record<string, unknown>;

const isObject = (v: unknown): v is Raw => typeof v === 'object' && v !== null && !Array.isArray(v);

function pick(from: Raw, keys: readonly string[]): Raw {
  const out: Raw = {};
  for (const k of keys) if (from[k] !== undefined && from[k] !== null) out[k] = from[k];
  return out;
}

// The export writes people as {asin, name} objects, or as one string.
const names = (v: unknown): unknown =>
  Array.isArray(v) ? v.map((p) => (isObject(p) ? p.name : p)).filter((n) => typeof n === 'string') : v;

function slimItem(item: Raw): Raw {
  const out = pick(item, ['asin', 'title', 'runtime_length_min', 'is_finished', 'percent_complete']);
  for (const k of ['authors', 'narrators']) if (item[k]) out[k] = names(item[k]);
  if (isObject(item.listening_status)) {
    out.listening_status = pick(item.listening_status, [
      'finished_at_timestamp',
      'time_remaining_seconds',
      'is_finished',
      'percent_complete',
    ]);
  }
  return out;
}

/** The export's titles, slimmed. Throws an Error fit for the screen. */
export function readAudibleExport(text: string): Raw[] {
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch {
    throw new Error('This file is not JSON. Export the library as JSON, not CSV.');
  }
  const list = isObject(parsed) ? parsed.items : parsed;
  const items = Array.isArray(list)
    ? list.filter(isObject).filter((i) => i.asin || i.title)
    : [];
  if (items.length === 0) throw new Error('No Audible titles were found in this file.');
  return items.map(slimItem);
}
