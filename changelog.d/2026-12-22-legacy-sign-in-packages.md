### Removed

- `internal/legacyoauth`, the pre-core single sign-on package. Its account code ran on no install since the identity flip; the claim type and the allow-list parser it still lent out are in `internal/cfaccess`. The bridge between core's sign-in and the books routes, which is live code, is now `internal/server/authbridge` (was `internal/server/legacyauth`).

### Fixed

- The Audible read-status and master-list imports accept a target account again. They looked it up in the retired user rows, so every account was "not a user"; they now read core's accounts, and refuse the system account, a disabled one and an unknown id.
- The library list warmer no longer warms the list for the system account or a disabled one when nobody is named `admin`.
- The boot warning about an empty Cloudflare Access allow-list reads the list Access uses. It read the GitHub and Google one, so it could warn when nothing was wrong, or stay silent when nobody could sign in.
