// file: core/web/packages/shell/src/types.ts
// guid: 5d9b3f60-2e81-4a47-bc15-8f0a6c2e7d93

// The extension API types of 07 §7.4.2, copied verbatim from the spec. The
// hooks and entry points it declares live beside their implementations and
// are re-exported from index.ts.

import type { MediaThemeInput } from '@mediacore/ui-kit';
import type { ComponentType, ReactNode } from 'react';
import type { SvgIconProps } from '@mui/material';
import type { ThemeOptions } from '@mui/material/styles';

export type Permission = `${string}:${string}`;

export interface ModuleManifest {
  readonly id: string;
  readonly version: string;
  readonly displayName: string;
  readonly pages: readonly string[];
  readonly nav: readonly string[];
  readonly settingsPanels: readonly string[];
  readonly widgets: readonly string[];
  readonly banners: readonly string[];
  readonly topBarItems: readonly string[];
  readonly userPage: readonly string[];
  readonly activityPanes: readonly string[];
  readonly setupSteps: readonly string[];
  readonly permissions: readonly Permission[];
}

export type Lazy = () => Promise<{ default: ComponentType }>;
export type Icon = ComponentType<SvgIconProps>;
export type PageId<M extends ModuleManifest> = M['pages'][number];
export type Perm<M extends ModuleManifest> = M['permissions'][number] | `core:${string}`;

export interface RouteContribution<M extends ModuleManifest> {
  id: PageId<M>;
  path: string;            // relative to /<module id>/, e.g. 'library/:id'
  lazy: Lazy;              // code-split; wrapped in Suspense + ErrorBoundary by the shell
  permission?: Perm<M>;    // advisory guard: renders "no access" instead of the page
  title?: string;
  // 'none' renders the page signed-in but outside the shell layout (no sidebar,
  // top bar, banners or setup gate): a page that is its own app, such as a phone
  // PWA. Default 'shell'. F9-03 addition, not in the 07 §7.4.2 text.
  layout?: 'shell' | 'none';
}

export interface NavContribution<M extends ModuleManifest> {
  id: M['nav'][number];
  label: string;
  icon?: Icon;
  to: PageId<M> | { page: PageId<M>; search?: string };
  permission?: Perm<M>;    // hidden when the user lacks it
  order?: number;
  // Selection rules (F9-03 prep; not in the 07 §7.4.2 text, see
  // seams.d/F9-03-prep-nav.md). matchPath is relative to /<module id>/ like a
  // route path, and an entry is selected when the location's pathname equals it
  // (default: the page's own path, query removed). matchSearch is the decoded
  // value of the `search` query parameter the entry additionally requires, so a
  // Library group can tell "All Books" ('') from "In Progress"
  // ('read_status:in_progress'); the rule is layout/sidebarSelection.ts.
  matchPath?: string;
  matchSearch?: string;
  // A React hook (FE-22): must be named use*, have stable identity, and obey
  // the rules of hooks. The shell calls it inside a dedicated <NavBadge>
  // component per entry, so the React Compiler and rules-of-hooks accept it.
  useBadge?: () => number | undefined;
  // One lowercase letter: the chord "g <goKey>" navigates to this entry. The
  // shell builds ui-kit's useKeyboardShortcuts table from its own routes
  // ("g s" -> /settings) plus these, so no ui-kit hook names a module route
  // (books' library entry sets 'l', HEAD's "g l"; FE8-5). A key the shell or
  // an earlier module (ID order) already uses is dropped with a console warning.
  goKey?: string;
  children?: readonly NavContribution<M>[];
}

export interface SettingsPanelContribution<M extends ModuleManifest> {
  id: M['settingsPanels'][number];
  label: string;
  lazy?: Lazy;             // a module panel, or omit and pass schemaSection for the schema form (§7.4.5)
  schemaSection?: string;  // config section path, e.g. 'modules.hello'
  permission?: Perm<M>;
  order?: number;
}

/** What a module's settings panels share while the Settings page is open. */
export interface SettingsSession {
  /** The shared form differs from what is saved. */
  dirty: boolean;
  saving?: boolean;
  /** One save of the whole shared form; rejects with the reason it failed. */
  save: () => Promise<void>;
  /** Back to what is saved. */
  discard: () => void;
}

/**
 * A module's shared settings form (F9-03 prep; not in the 07 §7.4.2 text, see
 * seams.d/F9-03-prep-pages.md). `Provider` wraps the whole Settings page, so the
 * panels (which read its context), `Banners`, `Footer` and `Dialogs` share one
 * state that outlives a tab switch. `useSession` is a hook called inside it.
 */
export interface SettingsSessionContribution {
  Provider: ComponentType<{ children: ReactNode }>;
  useSession: () => SettingsSession;
  /** Notices, shown above the tabs on every tab. */
  Banners?: ComponentType;
  /** A bar under the panels while one of this module's panels is shown. Without one the shell draws Save and Discard while the form is dirty. */
  Footer?: ComponentType;
  /** Dialogs a panel opens (folder browsers, confirmations): rendered at page level so they outlive the tab. */
  Dialogs?: ComponentType;
}

export interface PermissionsHints<M extends ModuleManifest> {
  view: readonly Perm<M>[];                 // any-of: needed to show the module at all
  actions?: Readonly<Record<string, Perm<M>>>; // named UI actions -> permission, for useAction()
}

export interface WidgetContribution<M extends ModuleManifest> {
  id: M['widgets'][number];
  placement: 'home' | 'system' | 'diagnostics';
  lazy: Lazy;
  permission?: Perm<M>;
  order?: number;
}

export interface BannerContribution<M extends ModuleManifest> {
  id: M['banners'][number];
  lazy: Lazy;              // rendered by the shell's main layout above page content; renders null when idle
  permission?: Perm<M>;
  order?: number;
}

export interface TopBarContribution<M extends ModuleManifest> {
  id: M['topBarItems'][number];
  lazy: Lazy;
  permission?: Perm<M>;
  order?: number;
}

/**
 * An entry of the account menu (behind the user's name in the top bar) that
 * opens a module page. It names a page, so it needs no manifest slot of its own:
 * it goes when the server does not declare its page. Not in the 07 §7.4.2 text.
 */
export interface AccountMenuContribution<M extends ModuleManifest> {
  id: string;
  label: string;
  icon?: Icon;
  to: PageId<M>;
  permission?: Perm<M>;
  order?: number;
}

/**
 * A row of the Users page as a module's slots see it: what ABO's account merge
 * needs (the username and status to refuse the system account, the roles, and
 * `merged_into_user_id` to hide a merged-away row). F9-03 prep: 07 §7.4.2 types
 * a row action's props as `{ userId, onDone }`, which cannot carry any of it;
 * see seams.d/F9-03-prep-pages.md.
 */
export interface UserPageUser {
  id: string;
  username: string;
  status: string;
  roles?: string[];
  merged_into_user_id?: string;
  email?: string;
  display_name?: string;
}

export interface UserRowActionProps {
  /** The row the action belongs to. */
  user: UserPageUser;
  /** The whole loaded list, for an action that picks a second account. */
  users: UserPageUser[];
  /** The action changed something: the page reloads its list and bumps every panel's refreshKey; a message is shown as the page notice. */
  onDone: (message?: string) => void;
}

export interface UserPanelProps {
  users: UserPageUser[];
  /** Bumped whenever a row action reports done or a panel calls onNotice, so a panel that lists its own records reloads. */
  refreshKey: number;
  /** Show a message as the page notice, reload the list and bump refreshKey. */
  onNotice: (message: string) => void;
}

export interface UserPageExtensions<M extends ModuleManifest> {
  tabs?: readonly { id: M['userPage'][number]; label: string; lazy: Lazy; permission?: Perm<M> }[];
  rowActions?: readonly {
    id: M['userPage'][number];
    label: string;
    lazy: () => Promise<{ default: ComponentType<UserRowActionProps> }>;
    permission?: Perm<M>;
  }[];
  // Rendered below the account table, in module ID then `order`, each under its label.
  panels?: readonly {
    id: M['userPage'][number];
    label: string;
    lazy: () => Promise<{ default: ComponentType<UserPanelProps> }>;
    permission?: Perm<M>;
    order?: number;
  }[];
}

export interface ActivityPaneContribution<M extends ModuleManifest> {
  id: M['activityPanes'][number];
  label: string;
  lazy: Lazy;
  permission?: Perm<M>;
  order?: number;
}

export interface SetupStepProps {
  /** Moves to the following step (a step can offer Skip); a no-op on the last. */
  onNext: () => void;
}

export interface SetupContribution<M extends ModuleManifest> {
  // Asked after login (and on /setup) whether this module still needs first-run
  // setup; books: !config.root_dir && !config.setup_complete (App.tsx:87-89).
  isRequired: () => Promise<boolean>;
  steps: readonly {
    id: M['setupSteps'][number];
    title: string;
    lazy: () => Promise<{ default: ComponentType<SetupStepProps> }>;
    // A hook (named use*, stable identity), called inside `provider`: whether the way
    // forward from this step is open. Absent means always open.
    useCanProceed?: () => boolean;
  }[];
  // Module-wide: wraps every step of this module and its finish hook, so the steps
  // share one draft (books keeps the whole wizard state there). Renders any
  // dialogs the steps open. F9-03 prep; not in the 07 §7.4.2 text.
  provider?: ComponentType<{ children: ReactNode }>;
  // A hook, called inside `provider`, returning the module's apply. Complete runs
  // every module's apply one after another in module ID order, stops at the first
  // that throws and shows its message.
  useFinish?: () => () => Promise<void>;
}

export interface TaskKindPresentation {
  label: string;
  color?: 'default' | 'primary' | 'secondary' | 'info' | 'success' | 'warning' | 'error';
  resultView?: Lazy; // renders a finished run's result in the Activity tasks pane
}

/**
 * Props of a module's inviteAccepted component. The shell's invite page shows
 * it once the invite is accepted and the session is open, above its Continue
 * button, e.g. for a credential the server hands out only once.
 */
export interface InviteAcceptedProps {
  username: string;
  /** true keeps the Continue button disabled (while a claim is in flight); false releases it. */
  holdContinue: (hold: boolean) => void;
}

export interface ModuleUIInput<M extends ModuleManifest> {
  routes: readonly RouteContribution<M>[];
  nav: readonly NavContribution<M>[];
  settingsPanels: readonly SettingsPanelContribution<M>[];
  permissionsHints: PermissionsHints<M>;
  // optional
  widgets?: readonly WidgetContribution<M>[];
  banners?: readonly BannerContribution<M>[];
  topBarItems?: readonly TopBarContribution<M>[];
  accountMenu?: readonly AccountMenuContribution<M>[];
  userPageExtensions?: UserPageExtensions<M>;
  activityPanes?: readonly ActivityPaneContribution<M>[];
  setup?: SetupContribution<M>;
  settingsSession?: SettingsSessionContribution;
  inviteAccepted?: ComponentType<InviteAcceptedProps>;               // shown after an invite is accepted, before leaving the page
  themeExtend?: ThemeOptions;                                         // merged by the shell, per module (§7.7)
  taskKinds?: Readonly<Record<`${M['id']}.${string}`, TaskKindPresentation>>;
  // No redirects field: the shell redirects no former page path (D13, D10);
  // a former bookmark lands on NotFound (§7.19 step 5).
  providers?: readonly ComponentType<{ children: ReactNode }>[];     // module-wide contexts
}

export interface ModuleUI<M extends ModuleManifest = ModuleManifest> extends ModuleUIInput<M> {
  readonly id: M['id'];
  readonly version: M['version'];
  readonly manifest: M;
}

export interface ShellConfig {
  // app.id must equal the preset's <meta name="mediacore-app"> (the one
  // app-ID source, §7.10); createShell refuses to mount on a difference
  // (FE7-8).
  app: { id: string; displayName: string; logo?: ComponentType };
  modules: readonly ModuleUI[];
  // No defaultMode here: the default mode and the mode key come from the
  // preset's <meta name="mediacore-theme"> (§7.7), the one source the boot
  // script also reads (FE6-2).
  theme?: Omit<MediaThemeInput, 'defaultMode'>;
  // No pre-shell storage-key option (D13): every shell preference is a
  // storageKey() name (§7.7), and no localStorage key that predates the shell
  // is read. ui-kit holds no key name: ConfigurableTable takes its full key
  // from its caller. The theme-mode key is the preset's themeStorageKey
  // (§7.10, FE6-2), not a createShell option.
}

export interface Shell {
  mount(target: string | Element): void;
  unmount(): void;
}
