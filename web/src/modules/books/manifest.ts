// file: web/src/modules/books/manifest.ts
// guid: aa8ba615-e4e1-4563-969d-3a4ef003a9d4

// Books' client-side manifest: the IDs of everything the books module contributes to the
// shell (07 §7.4.1), in the shape of core/module.UIDescriptor. The server declares the same
// lists and the shell drops a client item the server does not declare (07 §7.5.2).
//
// Generated from books' Go Manifest() (internal/books/ui_manifest.go) into manifest.gen.ts by
// TestBooksManifestTS_Fresh, so the client's slot IDs are the ones the server declares; the
// shell's defineModule types every slot by them, and booksModule.test.tsx checks that the
// module contributes exactly these.
//
// Not listed because the shell owns the page: Dashboard (home), Activity, System, Users,
// Settings and Diagnostics. Books fills them through widgets, user-page extensions and
// settings panels instead. What is still left out is listed in
// module.tsx's header.

export { manifest as booksManifest } from './manifest.gen';
