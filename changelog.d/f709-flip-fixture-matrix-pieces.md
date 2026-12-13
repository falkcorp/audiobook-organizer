### Changed

- CI fixture tests: the A/B/O flip crash matrix runs as six tests (`TestBootCrashMatrix_ABOFlip_Part1`..`6`) instead of three, and the fixture slicer sends a test named `..._Part<N>` to slice `(N-1) % slices` instead of hashing its name, so the pieces land in six different slices of internal/books. With three hashed pieces, two pieces and a MidM3 test shared one slice and timed it out at 25 minutes; one piece now takes about 370 s under -race.
