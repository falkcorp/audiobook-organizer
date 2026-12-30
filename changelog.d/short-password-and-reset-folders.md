### Fixed

- First-admin setup, accepting an invite and a password-reset link now say how long the
  password must be when it is too short or missing. They only said the request was
  malformed. Changing your own password names the missing or too short field too.
- `POST /api/v1/operations/set-internal-flag` refuses a key that holds a setting. It could
  write the stored library folder and Open Library folder that a factory reset deletes.
