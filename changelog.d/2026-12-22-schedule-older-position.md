### Fixed

- The library scan's saved schedule is read again by the parts of the app that still use the old settings. A schedule saved before the nightly order gained a job was refused, so they saw the 6-hour default in place of the saved interval, and every start and settings change logged an error. When the scan runs, and whether it is on, does not change.
