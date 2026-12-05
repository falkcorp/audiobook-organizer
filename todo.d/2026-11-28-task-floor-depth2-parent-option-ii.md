- [ ] **F7-09 #5087 follow-up: depth-2 parents contribute their floor only (option (ii))** —
      the task-start co-requirement design (v1.4.0, section 4.4, ruling D4(i)) credits a
      parent that is itself a child with its Start plus floor when judging its own
      children, which equals HEAD (no per-child check at any depth). Option (ii) would
      credit such a parent with its floor only, since its Start was judged against the
      enqueuing module's system grants, not the person. Needs the parent run's own
      parentage at the child's start; about 0.1 day. Not an owner question today; revisit
      after the #5087 build lands (cell C27 pins the current semantics).
