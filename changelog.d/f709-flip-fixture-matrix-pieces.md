### Changed

- CI fixture tests: the A/B/O flip crash matrix runs as six tests (`TestBootCrashMatrix_ABOFlip_Part1`..`6`) instead of three, and the fixture slicer sends a test named `..._Part<N>` to slice `(N-1) % slices` instead of hashing its name, so the pieces land in six different slices of internal/books. With three hashed pieces, two pieces and a MidM3 test shared one slice and timed it out at 25 minutes; one piece now takes about 370 s under -race.
- Crash matrix `KillAt` now clones the store only at the kill point it asks for. It used to keep a full in-memory copy of the store at every kill point of the boot, and under the flip `TestMidM3_HalfStoreIsNeverServed` grew past 7 GB and ran Fixture 5/6's runner out of memory. Peak is now about 1 GB.
