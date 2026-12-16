// file: web/src/test/booksSettingsPanel.tsx
// guid: f32ca9bb-adef-4c08-b5e0-ec688dff25ce

// One books settings panel as the shell's Settings page draws it at /settings/books.<id>
// (core/web/packages/shell/src/app/shellPages.tsx SettingsPage): the panel the books module
// contributes, inside booksSettingsSession's Provider, with the session's banners above it,
// its footer (Export / Import / Reset / Save Settings) under it and its dialogs at page level.
// The shell's panel list and unsaved-changes guard are left out: they are the shell's, and
// tested there.

import type { ComponentType } from 'react';
import { booksModule } from '../modules/books/module';
import { renderWithProviders } from './renderWithProviders';

/** Loads the books module's settings panel `id` through its lazy entry, as the shell does. */
async function loadPanel(id: string): Promise<ComponentType> {
  const panel = booksModule.settingsPanels?.find((p) => p.id === id);
  if (!panel?.lazy) throw new Error(`the books module has no settings panel ${id}`);
  return (await panel.lazy()).default as ComponentType;
}

/** Renders books' settings panel `id` under booksSettingsSession, at /settings/books.<id>. */
export async function renderBooksSettingsPanel(id: string) {
  const Panel = await loadPanel(id);
  const session = booksModule.settingsSession;
  if (!session) throw new Error('the books module has no settings session');
  const { Provider, Banners, Footer, Dialogs } = session;
  return renderWithProviders(
    <Provider>
      {Banners && <Banners />}
      <Panel />
      {Footer && <Footer />}
      {Dialogs && <Dialogs />}
    </Provider>,
    { initialEntries: [`/settings/books.${id}`] }
  );
}
