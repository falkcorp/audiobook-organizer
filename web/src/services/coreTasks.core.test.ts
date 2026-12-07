// file: web/src/services/coreTasks.core.test.ts
// version: 1.0.0
// guid: 3a8f5d21-7c64-4b09-9e2a-d1b7c4f60e85
// last-edited: 2026-12-06

// coreTasks' kind mapping against the kind-rename table. The Go source is the
// oracle (as taskKinds.core.test.ts uses it): this parses
// internal/books/cutover/kindrename/{map_gen,rules}.go and fails the moment
// kindForDef sends a def id somewhere the server's own bridge would not.

import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it } from 'vitest';
import { CORE_KIND_OF_DEF, defIdForRun, kindForDef, splitMode, TaskKindError } from './coreTasks';

const dir = resolve(import.meta.dirname, '../../../internal/books/cutover/kindrename');
const mapGen = readFileSync(resolve(dir, 'map_gen.go'), 'utf8');
const rules = readFileSync(resolve(dir, 'rules.go'), 'utf8');

function defTargets(): Map<string, { kind: string; rule: string }> {
  const m = /^var defTargets = [^\n]*\{\n([\s\S]*?)\n\}/m.exec(mapGen);
  if (!m) throw new Error('map_gen.go has no var defTargets');
  const out = new Map<string, { kind: string; rule: string }>();
  for (const l of m[1]!.split('\n').filter((x) => x.trim() !== '')) {
    const e = /^\t"([^"]+)":\s*\{(?:Kind: "([^"]+)", )?Rule: (\w+)/.exec(l);
    if (!e) throw new Error(`unparsed defTargets line: ${l}`);
    out.set(e[1]!, { kind: e[2] ?? '', rule: e[3]! });
  }
  return out;
}

function coreKinds(): Map<string, string> {
  const m = /func CoreKinds\(\) map\[string\]tasks\.Kind \{\n\treturn map\[string\]tasks\.Kind\{\n([\s\S]*?)\n\t\}/.exec(rules);
  if (!m) throw new Error('rules.go has no CoreKinds');
  const out = new Map<string, string>();
  for (const l of m[1]!.split('\n').filter((x) => x.trim() !== '')) {
    const e = /^\t\t"([^"]+)":\s*"([^"]+)",/.exec(l);
    if (!e) throw new Error(`unparsed CoreKinds line: ${l}`);
    out.set(e[1]!, e[2]!);
  }
  return out;
}

const targets = defTargets();

describe('kindForDef against kindrename', () => {
  it('reads the table in full', () => {
    expect(targets.size).toBeGreaterThan(250);
  });

  it('sends every registered def id where the table does', () => {
    const wrong: string[] = [];
    for (const [def, t] of targets) {
      if (t.rule === 'RuleRetired' || t.rule === 'RuleRepairs') continue;
      const got = kindForDef(def, {});
      if (got !== t.kind) wrong.push(`${def}: ${got} != ${t.kind}`);
    }
    expect(wrong).toEqual([]);
  });

  it('holds the T4 table verbatim', () => {
    expect(new Map(Object.entries(CORE_KIND_OF_DEF))).toEqual(coreKinds());
  });

  it('applies the run-level rules', () => {
    expect(kindForDef('library.scan', { force_update: true, include_root_dir: true })).toBe(
      'books.library.scan-full'
    );
    expect(kindForDef('library.scan', { force_update: true })).toBe('books.library.scan');
    expect(kindForDef('repairs.plan', { fixer_id: 'orphan-files' })).toBe('books.repairs.orphan-files');
    expect(() => kindForDef('repairs.apply', {})).toThrow(TaskKindError);
  });

  it('names every canonical books and core kind back by its def id', () => {
    const wrong: string[] = [];
    for (const [def, t] of targets) {
      if (t.rule !== 'RuleBooks' && t.rule !== 'RuleCore') continue;
      if (defIdForRun(t.kind) !== def) wrong.push(`${t.kind}: ${defIdForRun(t.kind)} != ${def}`);
    }
    expect(wrong).toEqual([]);
    expect(defIdForRun('books.library.scan-full')).toBe('library.scan');
    expect(defIdForRun('books.repairs.x', 'preview')).toBe('repairs.plan');
    expect(defIdForRun('books.repairs.x', 'live')).toBe('repairs.apply');
    expect(defIdForRun('books.retired.itunes.sync')).toBe('itunes.sync');
  });
});

describe('splitMode', () => {
  it('moves the mode keys out of params and decides the mode as the bridge does', () => {
    expect(splitMode({ dry_run: true, a: 1 })).toEqual({ params: { a: 1 }, mode: 'preview' });
    expect(splitMode({ dryRun: false, a: 1 })).toEqual({ params: { a: 1 }, mode: 'live' });
    expect(splitMode({ apply: true, dry_run: true })).toEqual({ params: {}, mode: 'live' });
    expect(splitMode({ apply: false })).toEqual({ params: {}, mode: 'preview' });
    expect(splitMode({ folder_path: undefined, force: true })).toEqual({
      params: { force: true },
      mode: 'live',
    });
  });
});
