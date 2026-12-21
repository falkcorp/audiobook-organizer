// file: web/src/services/runDisplayName.test.ts
// guid: 3b7f0e52-9c4d-4a18-8e61-d2a5c7f94b06

import { describe, expect, it } from 'vitest';
import { runDisplayName } from './api';

describe('runDisplayName', () => {
  it('names a metadata apply by its book count', () => {
    expect(runDisplayName('metadata.batch-apply-cached', { state: 'running', total: 70 })).toBe(
      'Applying metadata to 70 books'
    );
    expect(runDisplayName('metadata.batch-apply-cached', { state: 'queued', total: 1 })).toBe(
      'Applying metadata to 1 book'
    );
    expect(runDisplayName('metadata.batch-apply-cached', { state: 'succeeded', total: 3 })).toBe(
      'Applied metadata to 3 books'
    );
  });

  it('says only what it is doing before the count is known', () => {
    expect(runDisplayName('metadata.batch-apply-cached', { state: 'queued' })).toBe('Applying metadata');
  });

  it('leaves every other run to the label table', () => {
    expect(runDisplayName('library.scan', { state: 'running', total: 9 })).toBe('library.scan');
  });
});
