// file: core/web/packages/shell/test/connectionFeed.test.ts
// guid: 82586d5d-e75f-4607-b3b2-e2531c0f6778

// The feed between the realtime provider and the top bar's connection chip.

import { describe, expect, it } from 'vitest';
import { createConnectionFeed } from '../src/app/connectionFeed';

describe('createConnectionFeed', () => {
  it('starts open, tells subscribers each change once, and stops after unsubscribe', () => {
    const feed = createConnectionFeed();
    const seen: string[] = [];
    const off = feed.subscribe((s) => void seen.push(s));
    feed.set('open'); // already open: no news
    feed.set('reconnecting');
    feed.set('reconnecting');
    feed.set('open');
    off();
    feed.set('reconnecting');
    expect(seen).toEqual(['reconnecting', 'open']);
  });
});
