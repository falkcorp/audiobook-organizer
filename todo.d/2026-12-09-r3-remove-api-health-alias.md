- [ ] **TODO-R3-HEALTH-ALIAS** Remove the deprecated `/api/health` and
      `/api/v1/health` aliases of `/health` in R3, once the logs show no
      callers. F8-04a (#5294) kept them as aliases (same answer as `/health`,
      Basic-exempt, no redirect) and each logs `deprecated health path called`
      once per caller with its address and user agent
      (`internal/server/health_alias.go`). Before removing: grep prod's journal
      for that message over a full retention window and move any caller it
      names to `/health`. Then delete `health_alias.go`, the two gin routes in
      `setupRoutes`, the two `legacy_manifest.go` rows, `healthAliasPath` in
      `legacyAPIRedirect` (so they 404, not 301), and re-pin the
      basic-gate/public-route goldens, the legacy manifest counts and the
      cutover reach oracle (the two routes become R0-only).
