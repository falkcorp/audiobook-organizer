### Fixed

#### Activity page no longer floods the log with "operation lookup failed" warnings

When an activity request was abandoned (the page polled again or the user
navigated away), every operation left on the page failed its permission
lookup with `context canceled` and logged its own warning: 58,410 lines in
seven minutes on prod on 2026-12-16. A request whose client has gone now stops
looking operations up and logs nothing, and a real store fault is warned once
per request (the rest at debug).
