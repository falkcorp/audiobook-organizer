### Fixed

- The tasks flip's migration (M4) no longer fails the first boot when a stored
  task record disagrees with its older-format row. It used to run the old
  boot-time repair, whose writes the flip's retired storage claims refuse, so the
  boot stopped with "the claim's mode forbids this operation". The repair is now
  worked out in memory and the migration imports runs as the repair would have
  left them, without writing the old keyspace.
