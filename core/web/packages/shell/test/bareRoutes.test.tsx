// file: core/web/packages/shell/test/bareRoutes.test.tsx
// guid: 797e8ece-330f-4c99-9fe2-2a573ffdb2de

// RouteContribution.layout 'none' (F9-03): the page is signed-in but sits
// outside ShellLayout, so a page that is its own app (ABO's phone PWA) gets no
// sidebar or top bar. Every other module page stays inside the layout.

import type { RouteObject } from 'react-router';
import type { RealtimeSource } from '../src/contracts';
import { describe, expect, it } from 'vitest';
import { shellRouteObjects } from '../src/app/routes';
import { batcave } from './fixtures';

const INERT_SOURCE: RealtimeSource = { subscribe: () => () => {}, setTopics() {}, start() {}, stop() {} };
const paths = (rs: readonly RouteObject[] | undefined): string[] => (rs ?? []).map((r) => r.path ?? '').filter(Boolean);

describe('layout-less module routes', () => {
  it('puts a layout "none" page beside the layout, not inside it', () => {
    const base = batcave();
    const mod = { ...base, routes: [...base.routes, { id: base.routes[0].id, path: 'phone/*', lazy: base.routes[0].lazy, layout: 'none' as const }] };
    const [root] = shellRouteObjects([mod], INERT_SOURCE);
    const kids = root.children ?? [];
    const layout = kids.find((k) => (k.children ?? []).some((c) => c.index));
    const bare = kids.find((k) => k !== layout && !k.path);
    expect(paths(bare?.children)).toEqual(['batcave/phone/*']);
    expect(paths(layout?.children)).not.toContain('batcave/phone/*');
    expect(paths(layout?.children)).toContain(`batcave/${base.routes[0].path}`);
  });

  it('adds no extra branch when no module asks for one', () => {
    const [root] = shellRouteObjects([batcave()], INERT_SOURCE);
    expect((root.children ?? []).filter((k) => !k.path)).toHaveLength(1);
  });
});
