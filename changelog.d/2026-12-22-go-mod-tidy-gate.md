### Fixed

- Releases publish again: `go.mod` and `go.sum` no longer list packages that only the removed sign-in code used. CI now runs `make tidy-check`, so a change that leaves them untidy fails before it merges.
