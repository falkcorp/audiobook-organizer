<!-- file: docs/plans/2026-12-06-mobile-admin-pwa.md -->
<!-- version: 1.0.0 -->
<!-- guid: 26c72852-ccf8-44d1-a8ea-1fb2a6615579 -->
<!-- last-edited: 2026-12-06 -->

# Mobile admin app (installable PWA), plan

**Goal.** A phone-first admin surface for the owner: work the review queue,
fix a book's metadata, decide dedup pairs, and see what the server is doing.
Low priority and self-contained: it must not pull time from platform-core.

**Decision (owner, 2026-12-06): start as a PWA.** It lives inside the
existing React SPA under `/m`. Wrapped or native apps stay open as a later
step; the comparison below says when each would be worth it.

## Options compared

Four ways to get an admin app onto the owner's iPhone. "Reuse" means reuse of
the existing React/TypeScript SPA (`web/`).

| | 1. Installable PWA (in the SPA) | 2. Capacitor (wrap the SPA) | 3. React Native + Expo | 4. Native SwiftUI |
| --- | --- | --- | --- | --- |
| What it is | The SPA's `/m` routes, added to the home screen from Safari. | The same web build packaged in a native iOS shell (WKWebView) with native plugins. The closest thing to "compiling the JS into an app". | A real native UI written in React/TSX with RN components; Expo handles builds, signing and OTA updates. | A Swift app written from scratch. |
| Code reuse | ~100%: same components, `services/api.ts`, types, auth. | ~95%: the same `/m` screens; adds a plugin layer for push, haptics, Keychain. | Logic only: TS types, API call shapes, payload helpers (`lib/reviewPayload.ts`). No MUI or DOM, so every screen is rewritten in RN components. | None. Swift models and an API client for every endpoint used. |
| Effort (v1 screens) | Days. | PWA plus about a week for the shell, plugins, icons and signing. | 2 to 4 weeks. | 3 to 6 weeks, plus Swift upkeep. |
| Mac / Apple account | Neither. | Xcode on a Mac, or a cloud builder (Xcode Cloud, Capawesome, Codemagic). Apple developer account ($99/yr) for TestFlight; free signing expires every 7 days. | No Mac needed: EAS Build signs in the cloud. Still the Apple developer account for TestFlight/device installs (Expo Go works for dev only). | Xcode on the Mac and the Apple developer account. |
| Updates | Every server deploy, instantly. | Web layer can follow the server (remote URL) or ship with the binary; native layer needs rebuilds. | JS via EAS Update over the air; native changes need a rebuild. | A rebuild and install for every change. |
| Offline | Online only in practice; iOS gives web apps no background work. | Can cache and queue via plugins; limited background work. | Good: local storage, queued actions, background fetch. | Best: full background tasks, local DB. |
| Push | Web push on iOS 16.4+ for home-screen apps; needs a service worker, VAPID keys and a server sender. | APNs via a plugin; needs a server sender and the developer account. | APNs via expo-notifications; needs a server sender and the developer account. | APNs; same needs. |
| Auth behind Cloudflare Access | Session cookie, same origin. Access in standalone mode is awkward, so install from the LAN URL; off-LAN needs a VPN or an Access policy change. | Cookie session inside the webview; Access login can run in the webview, or a native HTTP plugin can send a service-token header. | Bearer API key in Keychain plus an Access service token header on every request; clean off-LAN, but needs a key-minting flow. | Same as RN. |
| Native feel | Good with care; no native swipe lists, haptics or widgets. | Same as PWA plus haptics, share sheet, Face ID via plugins. | Native lists, gestures, haptics; widgets need a small Swift extension. | Fully native, widgets, Shortcuts. |
| Upkeep | Shares the SPA's CI and deploys. Nothing extra. | A second build pipeline; Xcode/iOS SDK bumps (Apple requires current Xcode for uploads). | A separate RN codebase tracking the API; yearly Expo SDK upgrades. | A separate Swift codebase tracking the API; Xcode bumps. |

**Recommendation: PWA now (scaffolded in this PR).** Admin review is an
online, on-the-LAN task, and the PWA delivers it for a fraction of the cost
with nothing needed from the owner's Mac or Apple account.

**Someday, if the PWA falls short, go to Capacitor first**, not React Native:
it reuses the `/m` screens nearly as-is, so the jump costs about a week and
adds push, Face ID and a Keychain-held token. React Native with Expo is the
pick only if the webview feel itself is the problem (long swipe-heavy
review sessions), since it means rewriting every screen. SwiftUI is only
worth it for widgets, Shortcuts or deep offline use, and costs the most to
keep in step with the API.

Triggers that would justify leaving the PWA: wanting push without a VPN,
reliable off-LAN use, home-screen widgets with queue counts, or offline
review that syncs later. Whichever path, the endpoint map below is the API
surface unchanged.

Sources: [Expo, Apple Developer Program free vs paid](https://expo.dev/blog/apple-developer-program-explained-free-vs-paid),
[Expo, iOS development build for devices](https://docs.expo.dev/tutorial/eas/ios-development-build-for-devices.md),
[Capawesome, build and deploy iOS apps without a Mac](https://capawesome.io/blog/how-to-build-and-deploy-ios-apps-without-a-mac/),
[Capawesome, Xcode 26 requirement for Capacitor apps](https://capawesome.io/blog/xcode-26-requirement-for-capacitor-apps/).

## Auth and URLs

- The SPA authenticates with the server's session cookie (`apiFetch` sends
  `credentials: 'include'`). `/m` is same-origin, so nothing new is needed.
- An iOS home-screen app keeps **its own cookie jar**, separate from Safari.
  The owner logs in once inside the installed app. An app installed from
  one hostname is a different app from one installed from another.
- **Install from the LAN URL `https://books.babaracus.jdfalk.com/m`.** It is
  DNS-only to the server's private IP with a real certificate and no
  Cloudflare Access hop, so login is just the app's own login page.
- The public hostname sits behind Cloudflare Access. In standalone mode the
  Access redirect goes to the team domain, which iOS opens outside the app's
  scope; the cookie round trip is unreliable there. Away from home, the
  simplest path is a VPN (Tailscale/WireGuard) to the LAN URL. A later option
  is an Access bypass or service-token policy for the public hostname's `/m`
  and `/api` paths, which is an owner decision, not part of v1.
- A logged-out visit to any `/m` path goes to `/login` and returns to that
  path after login (the login page already honours `state.from`; the
  catch-all redirect now passes it for `/m` paths only).

## v1 screens and the endpoints behind them

All under `/api/v1`, all already used by the desktop UI.

| Screen | Reads | Writes |
| --- | --- | --- |
| Home (counts) | `GET /review/count`, `GET /dedup/stats`, `GET /operations/timeline` | none |
| Review queue | `GET /review/items?status=pending` | `POST /review/items/:id/approve` (with `if_updated_at`), `POST /review/items/:id/reject` |
| Book detail + metadata | `GET /audiobooks/:id`, `POST /audiobooks/:id/search-metadata` | `POST /audiobooks/:id/apply-metadata` (background mode, returns an op id) |
| Dedup review | `GET /dedup/candidates?status=pending&include_books=true` | `POST /dedup/candidates/:id/link` (keep A or B), `POST /dedup/candidates/:id/reject` |
| Tasks / ops | `GET /operations/timeline`, `GET /operations/v2/:id` | none in v1 |

Destructive actions (dedup link, review "combine") ask for confirmation.
Bulk and "all matching" actions stay desktop-only in v1 on purpose: a
fat-finger on a phone should never merge a whole filter.

## What ships in the scaffold PR

1. `web/public/manifest.json` and home-screen icons; `index.html` gets the
   manifest link, `apple-touch-icon`, `theme-color` and `viewport-fit=cover`.
2. `web/src/mobile/`: a lazy-loaded shell with bottom navigation and the five
   screens above, rendered **outside** `MainLayout` (no desktop drawer).
3. `App.tsx`: logged-in paths starting `/m` render the mobile shell, and
   the logged-out redirect carries `/m` paths through login. No other
   desktop code changes.
4. **No service worker in v1.** iOS installs to the home screen without one,
   and a caching worker would fight the build-ID stale-reload rule
   (`index.html` is served `no-store` on purpose). Add one only with push.

## Later (not v1)

- Web push for "review queue grew" or "op failed" (iOS 16.4+ supports push
  for installed web apps; needs a service worker, VAPID keys and a server
  sender).
- Swipe gestures on the review and dedup cards, cover images, audio sample
  compare for dedup pairs.
- A Capacitor, React Native or SwiftUI app if the PWA falls short (see
  Options compared).

## Test strategy and rollback

- Vitest render tests for the shell and screens with the API module mocked;
  `tsc` and eslint as in CI. Manual check on the phone after deploy.
- Rollback is reverting the PR: the change is additive and the desktop UI
  never routes into `/m`.
