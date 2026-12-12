### Changed

- File headers now carry only `file:` and `guid:`. The `version:` and `last-edited:` lines are gone from all 12,046 files that had them, and from the nine JSON `_header` objects. Generators (opsgen, permsgen, pebbleapi, sdkguard, kindrename, the api-client generator, tygo's header, the r2corpus recorders) no longer emit them. Git history is the version record; `main` is linear.

### Removed

- The release-time header bump: `scripts/bump_release_headers.py`, its test and exclude list, `make release-headers`, and `release-prod.yml`'s `release-headers` job. The TODO collector's `bump_version` option is gone with it.
