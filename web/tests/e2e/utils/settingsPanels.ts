// file: web/tests/e2e/utils/settingsPanels.ts
// guid: b9c29a2d-f255-4c6f-9435-765cf4ca9fca

// The shell's Settings page (core/web/packages/shell/src/app/shellPages.tsx SettingsPage)
// lists every module's panels in a list named "Settings panels"; each entry is a link to
// /settings/<module>.<panel>. A books panel is reached through that list or by going to
// settingsPath(<id>) directly. There is no tab strip: ABO's Settings page and its
// getByRole('tab') entries went at F9-03.
//
// The panel ids are booksModule's settingsPanels ids (web/src/modules/books/module.tsx):
// library, itunes, metadata, dedup, paths, performance, security, api-keys,
// notifications, tools, system, temp-login.

import { expect, type Locator, type Page } from '@playwright/test';
import { settingsPath, urlEndsWith } from './paths';

/** The panel-list entry for books panel `id`, matched on its link target, not its label. */
export function settingsPanelLink(page: Page, id: string): Locator {
  return page
    .getByRole('list', { name: 'Settings panels' })
    .locator(`a[href$="${settingsPath(id)}"]`);
}

/**
 * Switches to books panel `id` the way a user does, by its entry in the panel list, and
 * waits for its address. An in-page switch keeps the books form (one settings session for
 * every panel), so unsaved edits on another panel survive it; a page.goto would not.
 */
export async function openSettingsPanel(page: Page, id: string): Promise<void> {
  await settingsPanelLink(page, id).click();
  await expect(page).toHaveURL(urlEndsWith(settingsPath(id)));
}
