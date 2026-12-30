// file: web/src/modules/books/module.tsx
// guid: 30ff53b3-c280-42cd-8e7c-8dcddc43e243

// booksModule: everything the audiobook app contributes to the shell, bound to the manifest
// (07 §7.4.2, §7.11). main.tsx mounts it: createShell({ app, modules: [booksModule] }) (F9-03).
//
// Where a slot is filled differently from ABO's own page, and why:
// - activityPanes: one pane, 'operations', ABO's whole Activity page (the frame with the books
//   bindings). The pending-file-ops banner stays inside it, above the operations panel, as
//   today, rather than becoming a tab of its own.
// - settingsPanels: the nine books panels and, until the shell has its own, the three
//   shell-classified generic tabs ABO's Settings page carries (API Keys, Notifications,
//   Temp Login), all sharing booksSettingsSession's one form. ABO's tab strip, ?tab=
//   slugs and "advanced settings" switch are not the shell's: under the shell a panel is
//   /settings/books.<id>, and links that name a ?tab= or #slug move at the flip.
// - widgets and userPageExtensions: ABO's Dashboard, System, Diagnostics and Users pages come
//   in whole, piece by piece, so nothing they show today is lost at the flip. Each still calls
//   its HEAD or core routes through services/; moving them into core/web waits on native routes.
// - Page links inside the pages, widgets and LibrarySearch come from lib/pagePaths.ts, whose
//   BOOKS_BASE is '/books' (the module's routes, mounted under the shell's /books).

import { PhoneKeyOnAccept } from './invite/PhoneKeyOnAccept';
import { BooksAppProviders } from './BooksAppProviders';
import type { ComponentType } from 'react';
import BookmarksIcon from '@mui/icons-material/Bookmarks';
import CollectionsBookmarkIcon from '@mui/icons-material/CollectionsBookmark';
import FactCheckIcon from '@mui/icons-material/FactCheck';
import FolderOpenIcon from '@mui/icons-material/FolderOpen';
import LibraryBooksIcon from '@mui/icons-material/LibraryBooks';
import MenuBookIcon from '@mui/icons-material/MenuBook';
import PeopleIcon from '@mui/icons-material/People';
import WavesIcon from '@mui/icons-material/Waves';
import { Typography } from '@mui/material';
import { defineModule } from '@mediacore/shell';
import { booksThemeExtend } from '../../theme';
import type { Lazy } from '@mediacore/shell';
import { BooksBanners } from './layout/banners';
import { useReviewCount } from './layout/useReviewCount';
import { booksTaskKinds } from './layout/taskKinds';
import { booksManifest } from './manifest';
import { booksSettingsSession } from './pages/booksSettingsSession';
import { isBooksSetupRequired } from './pages/booksSetup';
import { BooksShellSetupProvider, useBooksSetupFinish, useLibraryPathCanProceed } from './pages/booksShellSetup';

/** Marker for the dark proof: present in a build only if something imports this module. */
export const BOOKS_MODULE_MARKER = 'books-module-defined-for-the-shell';

/** A `lazy` entry for the component a module exports as `name`. */
function named<P = object>(load: () => Promise<Record<string, unknown>>, name: string) {
  return async (): Promise<{ default: ComponentType<P> }> => ({
    default: (await load())[name] as ComponentType<P>,
  });
}

const page = (load: () => Promise<Record<string, unknown>>, name: string): Lazy => named(load, name);

/** A widget under a heading: the shell draws each widget as a bare card, ABO's page gave each a tab title. */
const titled =
  (title: string, load: () => Promise<Record<string, unknown>>, name: string): Lazy =>
  async () => {
    const C = (await load())[name] as ComponentType;
    return {
      default: () => (
        <>
          <Typography variant="h6" component="h2" gutterBottom>
            {title}
          </Typography>
          <C />
        </>
      ),
    };
  };

const libraryOf =
  (defaultPreset: 'standard' | 'fingerprints'): Lazy =>
  async () => {
    const { Library } = await import('../../pages/Library');
    return { default: () => <Library defaultPreset={defaultPreset} /> };
  };

export const booksModule = defineModule(booksManifest, {
  // The theme the books pages need on top of the shell's (signal palette, Drawer/Menu exit fixes).
  themeExtend: booksThemeExtend,

  routes: [
    { id: 'library', path: 'library', lazy: libraryOf('standard'), title: 'Library' },
    { id: 'fingerprints', path: 'fingerprints', lazy: libraryOf('fingerprints'), title: 'Fingerprints' },
    { id: 'book', path: 'library/:id', lazy: page(() => import('../../pages/BookDetail'), 'BookDetail'), title: 'Book' },
    { id: 'works', path: 'works', lazy: page(() => import('../../pages/Works'), 'Works'), title: 'Works' },
    { id: 'files', path: 'files', lazy: page(() => import('../../pages/FileBrowser'), 'FileBrowser'), title: 'File Browser' },
    { id: 'series', path: 'series', lazy: page(() => import('../../pages/Series'), 'Series'), title: 'Series' },
    { id: 'authors', path: 'authors', lazy: page(() => import('../../pages/Authors'), 'Authors'), title: 'Authors' },
    { id: 'author', path: 'authors/:id', lazy: () => import('../../pages/AuthorDetail'), title: 'Author' },
    { id: 'playlists', path: 'playlists', lazy: () => import('../../pages/Playlists'), title: 'Playlists' },
    { id: 'playlist', path: 'playlists/:id', lazy: () => import('../../pages/PlaylistDetail'), title: 'Playlist' },
    { id: 'collections', path: 'collections', lazy: () => import('../../pages/Collections'), title: 'Collections' },
    { id: 'collection', path: 'collections/:id', lazy: () => import('../../pages/CollectionDetail'), title: 'Collection' },
    { id: 'versions', path: 'versions', lazy: () => import('../../pages/TrashedVersions'), title: 'Trashed Versions' },
    {
      id: 'review',
      path: 'review',
      lazy: page(() => import('../../components/review/ReviewWorkspace'), 'ReviewWorkspace'),
      title: 'Review',
    },
    { id: 'chapters', path: 'chapters', lazy: () => import('../../pages/ChapterReview'), title: 'Chapters' },
    {
      id: 'profile',
      path: 'profile',
      lazy: () => import('../../pages/Profile'),
      title: 'Your profile',
    },
    // The phone admin PWA (docs/plans/2026-12-06-mobile-admin-pwa.md): its own app, so outside the shell layout.
    { id: 'mobile', path: 'm/*', lazy: () => import('../../mobile/MobileApp'), title: 'Books Admin', layout: 'none' },
  ],

  accountMenu: [{ id: 'profile', label: 'Your profile', to: 'profile' }],

  // booksNavItems minus the entries the shell owns (Dashboard, Activity, Diagnostics, System,
  // Users, Settings), in the same order, with the same selection rules. modules/books/
  // booksModule.test.tsx checks the two lists against each other.
  nav: [
    {
      id: 'library',
      label: 'Library',
      icon: LibraryBooksIcon,
      to: 'library',
      order: 10,
      goKey: 'l',
      children: [
        {
          id: 'library-all',
          label: 'All Books',
          icon: LibraryBooksIcon,
          // ?reset=1 makes Library.tsx do a true full reset; matchPath keeps the highlight on a plain visit.
          to: { page: 'library', search: 'reset=1' },
          matchPath: 'library',
          matchSearch: '',
        },
        {
          id: 'library-in-progress',
          label: 'In Progress',
          icon: MenuBookIcon,
          to: { page: 'library', search: 'search=read_status:in_progress' },
          matchSearch: 'read_status:in_progress',
        },
        {
          id: 'library-finished',
          label: 'Finished',
          icon: LibraryBooksIcon,
          to: { page: 'library', search: 'search=read_status:finished' },
          matchSearch: 'read_status:finished',
        },
        { id: 'fingerprints', label: 'Fingerprints', icon: WavesIcon, to: 'fingerprints' },
        { id: 'series', label: 'Series', icon: CollectionsBookmarkIcon, to: 'series' },
        { id: 'authors', label: 'Authors', icon: PeopleIcon, to: 'authors' },
      ],
    },
    { id: 'files', label: 'File Browser', icon: FolderOpenIcon, to: 'files', order: 20 },
    { id: 'works', label: 'Works', icon: MenuBookIcon, to: 'works', order: 30 },
    { id: 'playlists', label: 'Playlists', icon: MenuBookIcon, to: 'playlists', order: 40 },
    { id: 'collections', label: 'Collections', icon: BookmarksIcon, to: 'collections', order: 50 },
    { id: 'review', label: 'Review', icon: FactCheckIcon, to: 'review', order: 60, useBadge: useReviewCount },
  ],

  // ABO's Settings tab order. The shell lists panels by `order`.
  settingsPanels: [
    { id: 'library', label: 'Library', lazy: page(() => import('./pages/LibrarySettingsPanel'), 'LibrarySettingsPanel'), order: 10 },
    { id: 'metadata', label: 'Metadata', lazy: page(() => import('./pages/MetadataSettingsPanel'), 'MetadataSettingsPanel'), order: 30 },
    { id: 'dedup', label: 'Dedup', lazy: page(() => import('./pages/DedupSettingsPanel'), 'DedupSettingsPanel'), order: 40 },
    { id: 'paths', label: 'Paths', lazy: page(() => import('./pages/PathsSettingsPanel'), 'PathsSettingsPanel'), order: 50 },
    { id: 'performance', label: 'Performance', lazy: page(() => import('./pages/PerformanceSettingsPanel'), 'PerformanceSettingsPanel'), order: 60 },
    { id: 'security', label: 'Security', lazy: page(() => import('./pages/BlockedHashesSettingsPanel'), 'BlockedHashesSettingsPanel'), order: 70 },
    { id: 'api-keys', label: 'API Keys', lazy: page(() => import('../../components/settings/APIKeysTab'), 'APIKeysTab'), order: 80 },
    { id: 'notifications', label: 'Notifications', lazy: () => import('../../components/settings/NotificationsTab'), order: 90 },
    { id: 'tools', label: 'Tools', lazy: page(() => import('./pages/ToolsSettingsPanel'), 'ToolsSettingsPanel'), order: 100 },
    { id: 'system', label: 'System Info', lazy: page(() => import('./pages/SystemSettingsPanel'), 'SystemSettingsPanel'), order: 110 },
    { id: 'temp-login', label: 'Temp Login', lazy: page(() => import('../../components/settings/TempLoginTab'), 'TempLoginTab'), order: 120 },
  ],
  settingsSession: booksSettingsSession,
  // The guest's one-time phone-app key, on the shell's invite page after the accept.
  inviteAccepted: PhoneKeyOnAccept,
  permissionsHints: { view: [] },

  // Home is ABO's Dashboard (announcements, then the library widget); System is ABO's System
  // tabs as cards in tab order; diagnostics are ABO's Diagnostics page pieces in page order.
  widgets: [
    {
      id: 'announcements',
      placement: 'home',
      lazy: page(() => import('../../components/AnnouncementBanner'), 'AnnouncementBanner'),
      order: 0,
    },
    {
      id: 'library-home',
      placement: 'home',
      lazy: page(() => import('./pages/LibraryHomeWidget'), 'LibraryHomeWidget'),
      order: 10,
    },
    { id: 'system-info', placement: 'system', lazy: titled('System Info', () => import('../../components/system/SystemInfoTab'), 'SystemInfoTab'), order: 10 },
    { id: 'storage', placement: 'system', lazy: titled('Storage', () => import('../../components/system/StorageTab'), 'StorageTab'), order: 20 },
    { id: 'quota', placement: 'system', lazy: titled('Quota', () => import('../../components/system/QuotaTab'), 'QuotaTab'), order: 30 },
    { id: 'maintenance', placement: 'system', lazy: titled('Maintenance', () => import('../../components/system/MaintenanceTab'), 'MaintenanceTab'), order: 40 },
    {
      id: 'ai-diagnostics',
      placement: 'diagnostics',
      lazy: page(() => import('./pages/AIDiagnosticsWidget'), 'AIDiagnosticsWidget'),
      order: 10,
    },
    { id: 'ai-jobs', placement: 'diagnostics', lazy: page(() => import('../../components/AIJobsPanel'), 'AIJobsPanel'), order: 15 },
    {
      id: 'db-health',
      placement: 'diagnostics',
      lazy: page(() => import('./pages/DBHealthWidget'), 'DBHealthWidget'),
      order: 20,
    },
    { id: 'cache-stats', placement: 'diagnostics', lazy: page(() => import('../../components/CacheStatsPanel'), 'CacheStatsPanel'), order: 30 },
  ],
  banners: [{ id: 'books-banners', lazy: async () => ({ default: BooksBanners }) }],
  topBarItems: [
    { id: 'library-search', lazy: page(() => import('./layout/LibrarySearch'), 'LibrarySearch') },
    { id: 'feedback', lazy: page(() => import('../../components/feedback/FeedbackButton'), 'FeedbackButton') },
    // ABO's operations bell (the books feed, its row actions and details panel).
    { id: 'operations', lazy: page(() => import('../../components/layout/OperationsIndicator'), 'OperationsIndicator') },
  ],
  // ABO's whole Users page (accounts table, invitations, sign-ins drawer) as one tab, with
  // books' merge action and panels inside it as today. The shell's own table has no list
  // loader yet, and splitting the merge action out would lose invitations and the drawer.
  userPageExtensions: {
    tabs: [{ id: 'accounts', label: 'Accounts', lazy: () => import('../../pages/Users') }],
  },
  activityPanes: [{ id: 'operations', label: 'Operations', lazy: () => import('../../pages/ActivityLog') }],
  setup: {
    isRequired: isBooksSetupRequired,
    provider: BooksShellSetupProvider,
    useFinish: useBooksSetupFinish,
    steps: [
      {
        id: 'library-path',
        title: 'Library Path',
        lazy: named(() => import('./pages/LibraryPathStep'), 'LibraryPathStep'),
        useCanProceed: useLibraryPathCanProceed,
      },
      { id: 'tools', title: 'Tools', lazy: named(() => import('./pages/ToolsStep'), 'ToolsStep') },
      { id: 'ai', title: 'AI Setup (Optional)', lazy: named(() => import('./pages/AiSetupStep'), 'AiSetupStep') },
      {
        id: 'import-folders',
        title: 'Import Folders',
        lazy: named(() => import('./pages/ImportFoldersStep'), 'ImportFoldersStep'),
      },
    ],
  },
  taskKinds: booksTaskKinds,
  providers: [BooksAppProviders],
});
