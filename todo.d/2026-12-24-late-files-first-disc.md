- [ ] **LATE-FILES-RENUMBER** When the *first* disc arrives after the second was organized, the
      names planned for it are already taken in the library copy, so `addLateFiles`
      (`internal/organizer/late_files.go`) holds the files back with a warning. Rename the copy's
      own files in the same step instead. Books that were already partial before this fix (late
      files older than 72 hours) need a reviewed repair, not this automatic one.
