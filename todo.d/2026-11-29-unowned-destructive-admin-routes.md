- [ ] **UNOWNED-DESTRUCTIVE-ROUTES** Decide whether destructive admin routes
      stay open while no owner is set on the sign-in build.
      Factory reset (including its delete-library-files option) and backup
      delete fall back to any interactive admin while no owner is set (the
      SEC4-14 fallback, 05-authn §4.8). Restore and import were made
      operator-only in that state (S1). These two destroy data rather than
      apply it, so S1 left them out.
      Options:
      (a) keep the fallback;
      (b) operator-only until an owner is set, as for restore;
      (c) gate only the delete-library-files reset.
      The ruling goes in 05-authn §4.8 with cells.
      Found by the S1 auth review on 2026-11-29.
