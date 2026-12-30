### Added

- Your profile: click your name in the top bar and choose "Your profile". It shows how many books you finished, have in progress or gave up on, the hours you heard, books finished per month and year, your top authors, narrators and series, and what you played last. Your reading history downloads from there as a spreadsheet or JSON. Below that you can change your email and password, see the ways you can sign in, sign out your other sessions, and create or revoke API keys.
- An admin can download another account's reading history from the Users page. Each download is recorded in the activity log. Books hidden from the admin are left out.
- New API routes: `GET /api/v1/me/reading-stats`, `GET /api/v1/users/:id/reading-history` (needs `users.manage`) and `GET /api/core/v1/me/sign-ins`.
