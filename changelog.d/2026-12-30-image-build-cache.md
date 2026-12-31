### Changed

#### Image builds no longer push the test caches out

Every push to main saved the compiled layers of two image builds to the 10 GB
GitHub Actions cache. No later commit could reuse them, and they evicted Go test
caches that were a few hours old, so test jobs compiled everything again (one
fixture shard took 520 s instead of 255 s). Now only the layers that rarely change
are saved, the two image builds share one compile, and the cache cleanup job
prints what fills the cache.
