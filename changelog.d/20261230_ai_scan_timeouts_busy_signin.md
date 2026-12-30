### Fixed

- AI author scans: Start, Apply and Cancel give up after 60 seconds when the server does
  not answer, in place of waiting forever. After a Start with no answer the scan list is
  read again before another start is allowed, so a second paid scan is not queued.
- A first Cloudflare Access sign-in that collides with other account changes answers
  "busy, try again" (503) and is no longer treated as signed out.
