### Fixed

#### Deploy builds no longer report themselves as dirty

The deploy pipeline installs TagLib's headers into `third_party/taglib/include`,
and that copy includes `tlist.tcc` and `tmap.tcc`. Only `*.h` files there were
ignored, so the two `.tcc` files showed up as untracked and Go stamped every
pipeline build `vcs.modified`, which the app reports as `+dirty`. Everything
in that folder except the tracked `tag_c.h` is now ignored.
