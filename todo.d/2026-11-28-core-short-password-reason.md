- [ ] **CORE-SHORT-PASSWORD-REASON** Three of core's routes refuse a password
      problem with only the generic 400 `bad_request` "the request is malformed
      or incomplete", which names no reason, while `PUT /api/core/v1/me/password`
      answers a 422 that says why:
      - `POST /api/core/v1/auth/setup` with a too-short password (first-admin setup);
      - `POST /api/core/v1/auth/invites/accept` with a too-short password (accepting an invite);
      - `POST /api/core/v1/auth/temp-login/consume` with a reset link and no new
        password (a user following a password-reset link).
      A new user's first minute and a locked-out user's way back in both hit the
      unhelpful one. The fix is core's (`core/internal/authhttp`): answer the
      same 422 field error `/me/password` does. When it lands, regenerate the
      shell's recorded replies (`go test -run TestShellProblemFixture
      ./internal/authhttp/ -update` from `core/`): the fixture keys
      `POST /api/core/v1/auth/setup too-short`,
      `POST /api/core/v1/auth/invites/accept too-short` and
      `POST /api/core/v1/auth/temp-login/consume reset-link-without-new-password`
      record today's reply, and the shell's setup, invite and temp-login tests
      then show the new text. Found in the #5091 review fixes.
