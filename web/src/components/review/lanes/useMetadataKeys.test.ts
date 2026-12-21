// file: web/src/components/review/lanes/useMetadataKeys.test.ts
// guid: 8e746d4a-daa1-45e2-889c-956b80e4c7ce

import { act, renderHook } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import type { CandidateResult } from '../../../services/api';
import type { RowState } from '../spine/rowState';
import { useMetadataKeys, type MetadataKeysOptions } from './useMetadataKeys';

function row(id: string, withCandidate = true): CandidateResult {
  return {
    book: { id, title: id },
    status: withCandidate ? 'matched' : 'no_match',
    ...(withCandidate ? { candidate: { title: 'c', score: 1, source: 'audible' } } : {}),
  } as unknown as CandidateResult;
}

function press(key: string, extra: KeyboardEventInit = {}) {
  act(() => {
    window.dispatchEvent(new KeyboardEvent('keydown', { key, ...extra }));
  });
}

function setup(over: Partial<MetadataKeysOptions> = {}, states = new Map<string, RowState>()) {
  const opts: MetadataKeysOptions = {
    active: true,
    rows: [row('b1'), row('b2', false), row('b3')],
    rowState: (id) => states.get(id) ?? 'pending',
    onAction: vi.fn(),
    onToggleExpand: vi.fn(),
    onToggleSelect: vi.fn(),
    onManualSearch: vi.fn(),
    onRetrySearch: vi.fn(),
    onOpenBook: vi.fn(),
    ...over,
  };
  const hook = renderHook(() => useMetadataKeys(opts));
  return { opts, hook };
}

describe('useMetadataKeys', () => {
  it('j/k move the focus, clamped at both ends', () => {
    const { hook } = setup();
    press('j');
    expect(hook.result.current.focusedId).toBe('b1');
    press('j');
    press('j');
    press('j');
    expect(hook.result.current.focusedId).toBe('b3');
    press('k');
    expect(hook.result.current.focusedId).toBe('b2');
  });

  it('nothing acts before a row is focused', () => {
    const { opts } = setup();
    press('a');
    expect(opts.onAction).not.toHaveBeenCalled();
  });

  it('a applies and moves to the next book', () => {
    const { opts, hook } = setup();
    press('j');
    press('a');
    expect(opts.onAction).toHaveBeenCalledWith({ lane: 'metadata', type: 'apply', id: 'b1' });
    expect(hook.result.current.focusedId).toBe('b2');
  });

  it('a does nothing on a row with no candidate; r marks it no match', () => {
    const { opts } = setup();
    press('j');
    press('j');
    press('a');
    expect(opts.onAction).not.toHaveBeenCalled();
    press('r');
    expect(opts.onAction).toHaveBeenCalledWith({ lane: 'metadata', type: 'reject', id: 'b2' });
  });

  it('decided rows ignore the verdict keys', () => {
    const { opts } = setup({}, new Map([['b1', 'applied' as RowState]]));
    press('j');
    press('a');
    press('r');
    press('s');
    press('x');
    expect(opts.onAction).not.toHaveBeenCalled();
    expect(opts.onToggleSelect).not.toHaveBeenCalled();
  });

  it('s, x, Enter, /, Shift+R and o reach their handlers', () => {
    const { opts } = setup();
    press('j');
    press('x');
    expect(opts.onToggleSelect).toHaveBeenCalledWith('b1');
    press('Enter');
    expect(opts.onToggleExpand).toHaveBeenCalledWith('b1');
    press('/');
    expect(opts.onManualSearch).toHaveBeenCalledWith('b1');
    press('R', { shiftKey: true });
    expect(opts.onRetrySearch).toHaveBeenCalledWith('b1');
    press('o');
    expect(opts.onOpenBook).toHaveBeenCalledWith('b1');
    press('s');
    expect(opts.onAction).toHaveBeenCalledWith({ lane: 'metadata', type: 'skip', id: 'b1' });
  });

  it('keys typed into an input are typing, not shortcuts', () => {
    const { opts } = setup();
    press('j');
    const input = document.createElement('input');
    document.body.appendChild(input);
    input.focus();
    press('a');
    expect(opts.onAction).not.toHaveBeenCalled();
    input.remove();
  });

  it('cmd/ctrl chords are left to the browser', () => {
    const { opts } = setup();
    press('j');
    press('r', { metaKey: true });
    press('r', { ctrlKey: true });
    expect(opts.onAction).not.toHaveBeenCalled();
  });

  it('? toggles the help', () => {
    const { hook } = setup();
    press('?');
    expect(hook.result.current.helpOpen).toBe(true);
    press('?');
    expect(hook.result.current.helpOpen).toBe(false);
  });

  it('is silent while inactive', () => {
    const { hook } = setup({ active: false });
    press('j');
    expect(hook.result.current.focusedId).toBeNull();
  });
});
