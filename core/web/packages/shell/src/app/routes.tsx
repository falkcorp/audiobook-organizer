// file: core/web/packages/shell/src/app/routes.tsx
// guid: 3c7a0e58-9b26-4f41-a6d3-8e2f5b1c0d79

import { useEffect, useMemo, useState, type ComponentType, type ReactNode } from 'react';
import { Outlet, useNavigate, type RouteObject } from 'react-router';
import { DataState } from '@mediacore/ui-kit';
import { AuthProvider, InvitePage, LoginPage, ModulesHintsContext, RequireAuth, SetupPage, TempLoginPage, useAuth, useGrants } from '../auth';
import { RealtimeProvider } from '../realtime';
import type { RealtimeSource } from '../contracts';
import type { ModuleManifest, ModuleUI, RouteContribution } from '../types';
import { ConnectionFeedContext, createConnectionFeed } from './connectionFeed';
import { useMountedModules, useShellContext } from './context';
import { LazySlot } from './LazySlot';
import { ModulesGate } from './ModulesGate';
import { StaleBuildBanner } from './StaleBuildBanner';
import { NoAccessPage, NotFoundPage } from './Page';
import { ShellLayout } from './ShellLayout';

type ShellPages = typeof import('./shellPages');

/**
 * A shell page as a data-router lazy route (07 §7.10, FE-18): the pages are
 * one dynamic chunk, so /login with an empty cache fetches none of them.
 */
function shellPage(name: keyof ShellPages): Pick<RouteObject, 'lazy'> {
  return { lazy: () => import('./shellPages').then((m) => ({ Component: m[name] as ComponentType })) };
}

/** A source that never connects: the realtime provider of a signed-out tab. */
const INERT_SOURCE: RealtimeSource = { subscribe: () => () => {}, setTopics() {}, start() {}, stop() {} };

/**
 * Opens the realtime stream only for a signed-in user (the stream needs a session), and
 * publishes its link state to the top bar's connection chip (ConnectionFeedContext).
 */
function SessionRealtime({ source, children }: { source: RealtimeSource; children: ReactNode }) {
  const auth = useAuth();
  const [feed] = useState(createConnectionFeed);
  const live = auth.status === 'authenticated';
  // A signed-out tab has no stream to lose: the chip goes back to its quiet state.
  useEffect(() => {
    if (!live) feed.set('open');
  }, [live, feed]);
  return (
    <ConnectionFeedContext.Provider value={feed}>
      {/* No key: swapping the source restarts the stream in RealtimeProvider's effect. A key here
          remounted every page when the session resolved, so a signed-in visitor's invite or
          temp-login page lost the token it had already taken out of the address bar. */}
      <RealtimeProvider source={live ? source : INERT_SOURCE} onConnection={feed.set}>
        {children}
      </RealtimeProvider>
    </ConnectionFeedContext.Provider>
  );
}

/**
 * Module-wide providers, outermost first in module ID order (07 §7.4.2), around the
 * signed-in routes only. Which providers there are changes when the intersection
 * loads, and a new provider remounts everything inside it: around the sign-in pages
 * that remounted /invite and /login/temp at the moment they signed the visitor in,
 * dropping the token they had already taken out of the address bar and the
 * invite page's once-only result (a module's inviteAccepted content).
 */
function ModuleProviders({ children }: { children: ReactNode }) {
  const { modules } = useMountedModules();
  const providers = useMemo(
    () => [...modules].sort((a, b) => a.id.localeCompare(b.id)).flatMap((m) => (m.providers ?? []) as ComponentType<{ children: ReactNode }>[]),
    [modules],
  );
  return providers.reduceRight<ReactNode>((inner, P) => <P>{inner}</P>, children);
}

/**
 * The root route element: the providers that navigate or read the location
 * sit inside the data router (AuthProvider sends a signed-out session to
 * /login), then the realtime stream and the intersection; the module
 * providers wrap the signed-in routes below it (ModuleProviders). Everything that needs neither (client, theme, toasts, tasks) is
 * outside the router (createShell).
 */
export function ShellFrame({ realtime }: { realtime: RealtimeSource }) {
  const { client, registry } = useShellContext();
  const navigate = useNavigate();
  return (
    <AuthProvider client={client} onSignedOut={() => navigate('/login')}>
      <ModulesHintsContext.Provider value={registry}>
        <SessionRealtime source={realtime}>
          <ModulesGate>
            {/* Above every route, the sign-in pages included: a stale tab learns it at /login too. */}
            <StaleBuildBanner />
            <Outlet />
          </ModulesGate>
        </SessionRealtime>
      </ModulesHintsContext.Provider>
    </AuthProvider>
  );
}

/** A module page: waits for the intersection, 404s an unmounted module, guards its permission. */
function ModuleRoute({ moduleId, route }: { moduleId: string; route: RouteContribution<ModuleManifest> }) {
  const { status, modules } = useMountedModules();
  const grants = useGrants();
  const mounted = modules.find((m) => m.id === moduleId);
  const live = mounted?.routes.find((r) => r.id === route.id);
  useEffect(() => {
    if (live?.title) document.title = live.title;
  }, [live?.title]);
  if (status === 'loading' || status === 'idle') return <DataState status="loading" />;
  if (status === 'error' && !live) return <DataState status="error" error="The module list did not load, so this page cannot be shown." />;
  if (!live) return <NotFoundPage />;
  if (!grants(live.permission)) return <NoAccessPage />;
  return <LazySlot load={live.lazy} label={live.title ?? `${moduleId} ${live.id}`} />;
}

/**
 * The data router's route table: the shell routes of 07 §7.4.3 (their first
 * segments are ui.ReservedSegments()) and every compiled-in module's routes
 * under /<module id>/. The table is fixed at createShell; whether a module
 * page renders is decided per render by the intersection (ModuleRoute).
 */
export function shellRouteObjects(registry: readonly ModuleUI[], realtime: RealtimeSource): RouteObject[] {
  const routesOf = (layout: 'shell' | 'none'): RouteObject[] =>
    registry.flatMap((m) =>
      m.routes
        .filter((r) => (r.layout ?? 'shell') === layout)
        .map((r) => ({
          path: `${m.id}/${r.path}`,
          element: <ModuleRoute moduleId={m.id} route={r as RouteContribution<ModuleManifest>} />,
        })),
    );
  const moduleRoutes = routesOf('shell');
  // Signed-in pages outside the layout (RouteContribution.layout 'none').
  const barePages = routesOf('none');
  return [
    {
      element: <ShellFrame realtime={realtime} />,
      children: [
        { path: '/login', element: <LoginPage /> },
        { path: '/login/temp', element: <TempLoginPage /> },
        { path: '/setup', element: <SetupPage /> },
        { path: '/invite', element: <InvitePage /> },
        ...(barePages.length > 0
          ? [
              {
                element: (
                  <RequireAuth>
                    <ModuleProviders>
                      <Outlet />
                    </ModuleProviders>
                  </RequireAuth>
                ),
                children: barePages,
              },
            ]
          : []),
        {
          element: (
            <RequireAuth>
              <ModuleProviders>
                <ShellLayout />
              </ModuleProviders>
            </RequireAuth>
          ),
          children: [
            { index: true, ...shellPage('HomePage') },
            { path: 'activity', ...shellPage('ActivityPage') },
            { path: 'settings/*', ...shellPage('SettingsPage') },
            { path: 'system/*', ...shellPage('SystemPage') },
            { path: 'users', ...shellPage('UsersPage') },
            ...moduleRoutes,
            { path: '*', element: <NotFoundPage /> },
          ],
        },
      ],
    },
  ];
}
