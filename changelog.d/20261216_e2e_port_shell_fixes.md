### Fixed

#### Four web shell regressions the E2E port found (F9-03)

- Reloading or opening a Settings panel address (`/settings/books.library`) answered a
  JSON 404: `core/ui` took the dot in `<module>.<panel>` for a file extension. Paths under
  `/settings/` now always get the page. The old `/settings?tab=` addresses redirect there,
  so they were broken too.
- The books module never handed its theme to the shell, so the Review drawer's score
  breakdown crashed (`theme.vars.palette.signal` undefined) and the Drawer/Menu exit fixes
  were gone. `booksModule.themeExtend` now carries them (`web/src/theme.ts` `booksThemeExtend`).
- The top bar's "Connection lost" / "Connection restored" chip was never wired. The
  realtime client now reports the stream's link state (`RealtimeListener.onConnection`,
  relayed to follower tabs) and the shell passes it to `TopBarFrame`.
- The invite and temp-login pages remounted the moment they signed the visitor in (the
  module providers wrapped every route, and the realtime provider was keyed on sign-in),
  losing the token and the invite page's once-only phone key. Module providers now wrap
  the signed-in routes only, and the realtime provider is no longer keyed.

### Changed

- E2E specs ported to the shell UI: the sign-in, setup, invite and temp-login pages, the
  module list for specs that mock by patching `window.fetch` (`utils/mockModules.ts`).
