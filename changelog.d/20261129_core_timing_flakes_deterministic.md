### Fixed

- The storage test that checks the store rewrite asks for more start time as the store grows no longer fails on a busy machine: Pebble's own background compaction could merge the test's tables first, so the test now switches that compaction off (a test-only engine option, off in production) and checks the chunk count against the table count the engine reports.
- The data-migration test that checks shards run in parallel no longer depends on how many steps happened to overlap: the first steps now wait for every worker to be inside a step at once, which a sequential run can never do.
- The outbox test for a message row written by a newer build no longer races a relay left over from its first boot: the first boot's relay is now cancelled before the store is handed on, so nothing delivers the message before the test overwrites it.
