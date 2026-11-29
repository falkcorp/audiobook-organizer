### Fixed

- Tests: the guest-account boot tests no longer race at teardown. Two helpers in `internal/books` swap `http.DefaultTransport` for a Cloudflare fake after the App boots, so their restore ran before the App stopped (cleanups run last in, first out) and could write the transport while a deleted guest's background policy revoke was still reading it. `TestAccountLifecycle_DeletingAGuestEndsBothConcerns` failed under `-race` on a fixture shard this way. The shared `swapDefaultTransport` helper now stops the App before it restores the transport.
