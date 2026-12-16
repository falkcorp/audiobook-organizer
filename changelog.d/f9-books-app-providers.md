### Changed

- F9-03 prep: the platform shell now runs each module's first-run setup
  (`SetupGate` in the shell layout), and the books module brings ABO's app-wide
  providers to the shell (`BooksAppProviders`: its auth context, toasts,
  operation tracker, URL-state flush, the operations feed, the review-count
  poll, the server-shutdown overlay and the `/`, Ctrl+K and `?` shortcuts). The
  shutdown overlay moved out of `App.tsx` into `components/ServerShutdown.tsx`,
  shared by both. Dark until the flip: nothing renders the shell yet.
