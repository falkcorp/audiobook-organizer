- [ ] **CORE-SHORT-PASSWORD-REASON** Core's setup and invite-accept routes
      (`POST /api/core/v1/auth/setup`, `POST /api/core/v1/auth/invites/accept`)
      refuse a too-short password with only the generic 400 `bad_request`
      "the request is malformed or incomplete", which names no reason, while
      `PUT /api/core/v1/me/password` answers a 422 that says why. A new user's
      first minute (first-admin setup, accepting an invite) hits the unhelpful
      one. The fix is core's (`core/internal/authhttp`): answer the same 422
      field error `/me/password` does. When it lands, regenerate the shell's
      recorded replies (`go test -run TestShellProblemFixture
      ./internal/authhttp/ -update` from `core/`): the fixture keys
      `POST /api/core/v1/auth/setup too-short` and
      `POST /api/core/v1/auth/invites/accept too-short` record today's reply,
      and the shell's setup and invite tests then show the new text. Found in
      the #5091 review fixes.
