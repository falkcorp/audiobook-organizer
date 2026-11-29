- [ ] **FIXTURE-MEM-HOG** Find which race test process holds the memory in
      CI's fixture shards, and shrink it.
      On #5129 at `FIXTURE_JOBS: 3`, four of six `Fixture Tests (no -short,
      race)` shards peaked at 11.6 to 13.2 GB used of 16 GB. Shard 2/6 also
      swapped 868 MB. The default budget of 4 left hosted runners dying with
      "The runner has received a shutdown signal" (five times on 2026-11-29).
      The step's sampler reads only `/proc/meminfo`, so it cannot name the
      process.
      Steps:
      1. Add a per-process RSS sample to the step: the top three `go test` /
         `*.test` processes by RSS, every 30 s.
      2. Check the first suspect: the `internal/books/cutover` slices. Shard
         4/6's low point came right after cutover#4/5 finished, and 2/6's came
         late in the shard after cutover#2/5. Look for retained stores or
         fixtures between tests and for a parallel-test fan-out.
      3. Once the hog is fixed, consider going back to the CPU-count budget,
         and bringing the job limit back toward the 35-minute per-PR figure.
      If a shard dies again at budget 3, budget 2 is pre-authorized (new PR,
      with its wall-time cost noted).
