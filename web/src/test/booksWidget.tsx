// file: web/src/test/booksWidget.tsx
// guid: 8231bbe8-a467-4cf2-ba68-5bda99450663

// One widget the books module contributes to a shell page (Home, System, Diagnostics),
// loaded through its lazy entry as the shell's widget host loads it and rendered alone.
// The shell's own page around it (title, card, empty and error states) is the shell's,
// and tested there.

import type { ComponentType } from 'react';
import { booksModule } from '../modules/books/module';
import { renderWithProviders } from './renderWithProviders';

/** Loads books' widget `id`, then renders it. Awaiting the load first keeps a synchronous first assertion valid. */
export async function renderBooksWidget(id: string, options: { initialEntries?: string[] } = {}) {
  const widget = booksModule.widgets?.find((w) => w.id === id);
  if (!widget) throw new Error(`the books module has no widget ${id}`);
  const Widget = (await widget.lazy()).default as ComponentType;
  return renderWithProviders(<Widget />, options);
}
