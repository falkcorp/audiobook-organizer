### Fixed

- `TestPerimeter_ThroughTheRunningApp` waits for the store's warmup before comparing `/health`, so warmup finishing between the reference and live requests no longer fails the routed case.
