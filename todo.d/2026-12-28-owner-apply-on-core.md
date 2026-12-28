- [ ] **REPAIRS-OWNER-APPLY-ON-CORE** Applying a repair row that only the owner may
      apply (folder-books rows such as "link to the copy in another folder") has
      had no working path since repairs moved to core: no task kind puts the
      owner's approval on the run. The fixer half still works and is tested
      (`repairrun.ApplyAsOwner`). Needed: a way to start a Live run for one
      owner-only row with the owner's verified sign-in, the owner marker on that
      row's `Replan` and `Apply` (`repairs.WithOwnerApply`), and an undo-log note
      of who approved it (`undo.ChangeTypeRepairOwnerApply`) before the first
      write. The rules it must keep are in `internal/repairs/owner_ctx.go`.
