### Changed

#### Repair previews no longer wait for repairs to finish

A preview of a repair (the plan you review before applying it) only reads the
library, but it used to wait in line behind every repair that was being
applied, and an applied repair then waited behind it in turn. Previews now run
beside repairs being applied. They still run one at a time among themselves.
Applying a repair works as before: each change is checked again just before it
is written, and one that no longer matches the preview is skipped.

This holds for every repair on the Repairs page, and each one's preview has
been checked to write nothing to the library. Other maintenance jobs are
unchanged for now: their previews still wait as before until each one has been
checked the same way.
