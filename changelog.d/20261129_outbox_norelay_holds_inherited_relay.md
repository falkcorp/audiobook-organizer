### Fixed

- The outbox tests that boot a second time on a crashed or closed store with the relay switched off (`noRelay`) no longer race a relay run left over from the first boot: the test rig now parks such an inherited run at the top of its body until the test calls `startRelay`, so nothing delivers before the test's "nothing yet" check (the merge-queue failure "the effect of an uncommitted batch is visible"). Crash recovery stays the real one, because the run is resumed by the executor as before and only its delivery waits.
