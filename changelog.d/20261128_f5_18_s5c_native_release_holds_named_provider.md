### Fixed

- The native release-holds body (`providerhttp.Registry.ReleaseHolds`) refuses a run that names a provider, before any hold is read or released, because it has no per-provider filter yet and releasing every hold for a run that named one would release the others unasked. The error names no scope. The filter is F7-09 (a) and matches the provider instance ref only.
- A promise cell (`TestNativeReleaseHolds_PromiseF7_09`) fails the build once any production code outside `providerhttp` wires the native body while it still refuses a named provider, using a syntactic scan (`archtest.NativeReleaseHoldsReachable`); it skips, naming F7-09 (a), until then. A cell in `internal/server` pins that the app's backend is the interim one.
