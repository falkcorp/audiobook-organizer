### Fixed

#### Activity lookups ignore canceled work

Regression tests now check that a canceled or expired lookup stays quiet even
when the page request remains active and the error is wrapped. Real store
failures still produce a warning once per request.
