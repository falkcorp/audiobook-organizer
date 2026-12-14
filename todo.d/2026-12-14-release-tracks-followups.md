- [ ] **Release tracks (#5306): give the stable promotion what `release-prod.yml` used to do**
      `release-channels.yml` promotes without rebuilding, so two things the rebuilt stable cut did
      have no home yet: (1) scriv's `CHANGELOG.md` collection (reusable-release's collect-changelog
      jobs, ci-bot environment) and (2) the Docker image (prerelease.yml builds none). Do both on a
      stable promotion, the image from the promoted release's own binary, not a rebuild. Then retire
      `release-prod.yml` or keep it only as an emergency rebuild.
- [ ] **Release tracks (#5306): the core updater reads the channel manifests**
      `core.updater.channel` becomes `bleeding-edge`/`nightly`/`stable` (default `stable`;
      `prerelease` and HEAD's `develop` map to `bleeding-edge`, reported), and the updater reads
      `release-channels/<channel>.json` and takes the asset name and sha256 from it. Edit 05-updater
      5U.12/5U.13 and the config table. After the F8-04b flip.
