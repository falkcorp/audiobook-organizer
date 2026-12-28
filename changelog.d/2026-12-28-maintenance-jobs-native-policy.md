### Changed

- The 32 older maintenance jobs state how they resume after a restart in the new job
  system's own terms instead of translating the old system's. What happens on a restart
  does not change: two jobs continue from their checkpoint, the other 30 start again from
  the top.
