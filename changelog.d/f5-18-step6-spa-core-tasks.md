### Changed

#### Web app: operations read from core's task routes (F5-18 step 6)

The Activity page, the operations bell, the operations store, the Maintenance tab and every operation start, cancel, discard, retry and log read now use core's `/api/core/v1/tasks` routes through the generated `@mediacore/api-client`, in place of `/api/v1/operations*`, `/api/v1/op-defs` and `/api/v3/ops*`. A start names the core kind (`books.<def id>`, or the core kind for the ones core owns) and sends an explicit `preview` or `live` mode. The SPA keeps its own status names and maps core's run states to them at the boundary. The operations event stream is gone: the store polls every 3 seconds while anything runs and every 15 seconds otherwise, until F6 brings an event stream. The Playwright mocks serve core's run shapes.

What changes for a user: Retry is offered only for a run waiting on a decision (it resumes it), since core keeps no params to start a failed run again. A failed run shows core's reason code, not a sentence. The log download is the first 1,000 lines as a text file. The Maintenance tab has no "On start" toggle, and a schedule set by configuration shows "Set by …" and cannot be edited.
