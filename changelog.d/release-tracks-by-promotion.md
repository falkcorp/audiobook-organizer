### Changed

- Releases now have three tracks built by promotion: every push to `main`
  publishes the next plain version (`v0.232.N`) as a GitHub prerelease
  (bleeding-edge); a green Nightly Full CI run moves the nightly track to the
  newest release it covers; a nightly that holds for `STABLE_PROMOTE_DAYS`
  (default 3) with nothing reverted becomes stable, which clears its prerelease
  flag and marks it Latest. No build is ever rebuilt, and there are no more
  `-rc.N` tags or stray draft releases. Each track has a manifest on the
  `release-channels` branch (`docs/process/release-tracks.md`). The every-10-RCs
  stable rebuild is gone.
