<!-- file: docs/executive-summaries/2026-12-16-shell-e2e-port-executive-summary.md -->
<!-- guid: f2be02a3-3c6f-4163-8aa7-846a43f159b5 -->

# Browser tests back on the new web shell (2026-12-16)

## What was wrong

The new web shell (the R4 change that gives every page its new frame) went in
without its browser tests running. Once they ran, 67 of them failed. Most were
tests still looking for the old screens, but four were real problems a user
would have hit:

- **Settings links broke on reload.** Opening or refreshing a Settings page such
  as the Library panel showed a raw error instead of the page. Old Settings
  bookmarks were redirected there, so they broke too.
- **Review crashed on the score breakdown.** The app's own colours never reached
  the new frame, so opening a duplicate's score breakdown crashed the Review page.
  Two fixes that stop a closed menu or side panel from blocking every click were
  also missing.
- **No "Connection lost" notice.** The top bar no longer said when the live
  connection to the server dropped or came back.
- **Invite links lost their one-time phone key.** Accepting an invite reset the
  page right as it signed the person in, so the phone key it shows only once
  disappeared, and a signed-in person opening an invite saw "missing its token".

## What changed

All four are fixed, and the failing tests now drive the new screens.

## What is left

Nothing. The browser tests pass on GitHub's machines on main (373 passed, 1
skipped). One picture-comparison test differs only on the cloud sandbox's
fonts and matches on GitHub's machines, so its reference image stays.
