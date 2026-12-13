### Changed

- Updater: the core updater now downloads through its own client, built by the kernel on core's guarded outbound transport (private-address guard, https-only redirects, 30 s to response headers, no whole-request deadline). The updater's idle, total-time and size bounds still cap a download, so a ~150 MB release isn't cut off the way the shared 32 MiB / 30 s policy would cut it. Closes 05-updater §5U.13 item 7 (owner ruling 2026-12-13).
