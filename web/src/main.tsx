// file: web/src/main.tsx
// guid: 1a2b3c4d-5e6f-7a8b-9c0d-1e2f3a4b5c6d

import { createShell } from '@mediacore/shell';
import { booksModule } from './modules/books/module';
import { SHELL_APP_ID } from './shellAppId';

// The platform shell owns the page (07 §7.4.2, F9-03): the data router, the
// sign-in pages, the layout, Home, Activity, Settings, System and Users. The
// books module brings ABO's pages under /books/ and fills the shell's slots;
// its providers (modules/books/BooksAppProviders.tsx) carry what App.tsx and
// this file used to mount around the app.
createShell({ app: { id: SHELL_APP_ID, displayName: 'Audiobook Organizer' }, modules: [booksModule] }).mount('#root');
