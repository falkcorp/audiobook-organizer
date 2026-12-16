// file: web/src/modules/books/pages/AIDiagnosticsWidget.test.tsx
// guid: eb247f81-91d6-4282-aa7c-5729d99b01a0

// Books' `ai-diagnostics` widget on the shell's System page (placement "diagnostics"), rendered
// through the module's own widget entry. Ported at F9-03 from
// components/diagnostics/diagnosticsSplit.test.tsx (F9-04 slice 3), whose frame and composed-page
// halves went with ABO's Diagnostics page; the System page order is booksModule.test.tsx's.

import { screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { renderBooksWidget } from '../../../test/booksWidget';

describe('books ai-diagnostics widget', () => {
  it('has the intro and categories, and no page heading or database card', async () => {
    await renderBooksWidget('ai-diagnostics', { initialEntries: ['/system?category=dedup'] });
    expect(screen.getByText(/Export library data for analysis/)).toBeInTheDocument();
    expect(screen.getByText('Deduplication')).toBeInTheDocument();
    expect(screen.queryByRole('heading', { name: 'Diagnostics' })).toBeNull();
    expect(screen.queryByText('Database Health')).toBeNull();
    // ?category= still selects a card on the shell's System page.
    expect(screen.getByRole('button', { name: /Submit to AI/ })).toBeEnabled();
  });
});
