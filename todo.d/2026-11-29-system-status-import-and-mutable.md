- [ ] **AUTH-SYSSTATUS-2** Decide whether the system status should be refused
      outside the restore path for any ID but `auth.SystemUserID`. Two sites
      still read it by status: `auth.CheckImportUser` (`core/auth/import_check.go`)
      accepts the system status for any ID, and `mutable` (`core/auth/users.go`)
      refuses admin changes to any row in the system status. Both fail closed
      today (a row in that status cannot sign in and no admin can change it),
      and the restore hook now clamps such rows on an uncovered restore. Cost of
      keying both on the ID: an import holding such a row is refused (check the
      HEAD export first), and the tests that build a `u-_system` row in the
      system status to stand for the system user (users, sessions, templogin,
      merge) move to `SystemUserID`.
