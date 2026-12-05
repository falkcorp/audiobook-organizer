### CI

- The short-test shard step in `ci.yml` now prints the runner's available memory, swap use and load every 30 seconds (`shard-mem:` lines), the same sampler the fixture shards use. About a third of pull-request runs lose shard 4/4's runner with "The runner has received a shutdown signal"; the cause is unknown, and the next lost runner will now show its last memory reading. No concurrency cap and no check name or time limit changes.
