- [ ] **TODO-OWNER-SCOPE** Owner-scope the other cutover task-import methods (follow-up after the F5-18 flip; coordinator ruling 2026-11-28) —
      the N1 StampView ownership check (`lateTasks` scoped per manifest, `ErrStampNotOwned`) does not cover Run, Clock, Stamp or Debounce. RenameKind is scoped now (`ErrRenameNotOwned`: both `from` and `to` must be the module's own kinds, so a `core.*` name on either side is refused), because a rename moves the definition snapshot, and its View rule, onto the new name; nothing outside tests calls it yet, so no cutover loses anything.
      A plain owner check would break M4, because books' cutover legitimately imports core-kind rows. The ruled rule is (b): the kind's
      module is the stamping module, OR it is a `core.*` kind in the kernel's enumerated registered core-kind set (no wildcard).
      Core kinds books' M4 imports today: Run (m4 step.go:348) covers 7 kinds: core.ai.batch-poll, core.diagnostics.export,
      core.integrations.release-holds, core.log.journal.prune, core.storage.census, core.storage.compact and core.window.nightly.
      Clock (m4 clocks.go:324) covers 3 kinds: core.storage.compact, core.log.journal.prune and core.window.nightly. Stamp
      (stamps.go:212) and Debounce (markers.go:174) take the renamed kind, so check the kindrename table's 10 core targets. Pause
      and StandDown carry no kind. Needs a cell per method, plus mutants for the foreign-module kind, an unregistered core kind and
      a registered core kind.
