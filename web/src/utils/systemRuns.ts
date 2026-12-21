// file: web/src/utils/systemRuns.ts
// guid: 23835428-abd4-4678-8c45-95282de4e269

/** The fields systemRunIds reads from a run. */
export interface SystemRunCandidate {
  id: string;
  parent_id?: string | null;
  /** 0 = alert (bell + activity), 1 = activity only: core's run notify. */
  notify_level?: number;
}

/** How far up a run's parents systemRunIds looks for a person's run. */
const MAX_PARENT_DEPTH = 16;

/**
 * The ids of the SYSTEM runs in a window: runs core marks activity-only
 * (notify_level 1: started by a schedule, the boot, a timer or a debounce
 * flush, unless the kind asks for the bell) that no run a person started sits
 * above. They belong in the Activity page's System section, not the bell. A
 * run started under a person's run (a follow-on child) is that person's work
 * and stays in the bell even though core marks children activity-only.
 */
export function systemRunIds(ops: readonly SystemRunCandidate[]): Set<string> {
  const byId = new Map(ops.map((op) => [op.id, op]));
  const out = new Set<string>();
  for (const op of ops) {
    if ((op.notify_level ?? 0) !== 1) continue;
    let parent = op.parent_id ? byId.get(op.parent_id) : undefined;
    let personAbove = false;
    for (let depth = 0; parent && depth < MAX_PARENT_DEPTH; depth++) {
      if ((parent.notify_level ?? 0) === 0) {
        personAbove = true;
        break;
      }
      parent = parent.parent_id ? byId.get(parent.parent_id) : undefined;
    }
    if (!personAbove) out.add(op.id);
  }
  return out;
}

/**
 * Whether a rendered row is a system run: a real run by its id, a synthetic
 * group row by its members (the store folds person and system runs apart, so
 * a group is wholly one or the other).
 */
export function isSystemRow(
  row: { id: string; group?: { memberIds: readonly string[] } | null },
  systemIds: ReadonlySet<string>
): boolean {
  if (systemIds.size === 0) return false;
  const first = row.group?.memberIds[0];
  return systemIds.has(first ?? row.id);
}
