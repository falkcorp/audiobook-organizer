### Changed

#### Two CI guards green again after the shell flip and coredoc

- `server.LegacyBasicExemptAssets` is deleted: since the F9-03 shell flip core's UI mount owns "/" and the Basic gate's static-asset exemption is core's `ui.BasicExemptAssets` (the same rule), so the books copy was dead and failed the Deadcode Ratchet. The gate tests now read core's rule; the exempt-set golden is unchanged.
- The tasks flip's on-for-good guard (`internal/arch`) lists `core/internal/cmd/coredoc` as a known `TasksBoot: true` writer, beside core's hello example: it is core's reference generator, a separate binary in core's module that boots core over an in-memory store, reads its registries and exits.
