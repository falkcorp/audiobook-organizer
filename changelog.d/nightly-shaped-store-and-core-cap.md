### Fixed

- Nightly Full CI can go green again. The production-shaped store generator
  wrote its cloned plan rows, plan-row indexes and run events under fresh IDs
  that no run owned, so the tasks cutover quarantined about 320,000 of them and
  the shaped cutover suite failed. Those families are now keyed under the
  store's real runs, and each cloned event gets its own sequence number. The
  shaped suite now also expects stage 1's own known quarantine (the shadowed
  hardcover credential). Core's nightly tests get a 75-minute job cap instead of
  30, which cancelled them before they finished.
