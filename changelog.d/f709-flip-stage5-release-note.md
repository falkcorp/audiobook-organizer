### Changed

#### Release note: what behaves differently after the F7-09 integrations flip

The F7-09 flip moves metadata sources, AI endpoints, Deluge, webhooks,
library roots and the full-text index onto mediacore. Each change an operator
or API client can see is listed here. Rulings are numbered as in the PR.

- **Releasing provider holds takes an instance.** The release-holds task and
  `DELETE /api/core/v1/integrations/metadata/instances/{id}/hold` filter by
  instance Ref (R6). A bare ID is read as `metadata/<id>`. That matches HEAD's
  provider IDs, because M6 keeps them.
- **Changing import paths needs an interactive admin.** `POST` and `DELETE
  /api/v1/import-paths` write `core.library.roots`, which is protect admin.
  Holding `settings.manage` is no longer enough. With auth off both answer
  403.
  - A new import root may still be any absolute directory an admin names
    (R23).
  - An import-root ID can be reused after a full remove, because
    `counter:import_path` is retired.
- **HEAD's default path prefixes are gone.** Exclusion markers and other
  path-taking books routes accept only paths inside a registered root (the
  library or an import path). `/home`, `/media` and `/mnt` no longer pass on
  their own. Browsing outside the roots is operator-only, and no route serves
  it yet (R23).
- **The folder picker browses inside the roots only.** Inside them it works
  as before (R33): the "Import Audiobook File" dialog lists and picks files
  with their size, excluded folders are marked and can be included again, and
  the root's free space and access are shown. HEAD's "Library <size>" chip is
  gone: HEAD's own browse route never filled it.
- **The breaker opens after 5 failures in a row.** HEAD held a provider
  after a single 5xx. Core holds it after 5 consecutive failures (R31). A
  Hardcover "200 with errors" refusal no longer sets a hold. Webhook
  receivers keep core's rule: one 5xx holds a receiver for 30 minutes.
- **Google Books daily limits are carried onto the google-books instance.**
  M6 writes `google_books_daily_limit`, `google_books_background_daily_limit`
  and `google_books_fallback_daily_limit` into the instance's
  `Limits.Daily`, applying HEAD's rules (R32):
  - unset means 1000 total and 800 background;
  - a negative value means 0;
  - a positive fallback can only lower the background cap;
  - the background cap never exceeds the total.

  The quota day still starts at midnight America/Los_Angeles. The three
  settings keys are no longer read after the flip. Change the instance's
  limits instead.
- **The embedding URL and the OpenAI key are set separately.** `PUT
  /api/v1/config` refuses instance credentials (`openai_api_key`, metadata
  source keys, the Deluge password) with 422, so a key is changed with the
  instance PUT (R12, R30).
  - A key-only instance PUT moves no destination, so it needs no destination
    check.
  - Core's egress guard still applies when the request is sent: a
    private-address endpoint without `Local` or `lan_allow` is refused.
  - Moving an instance's URL drops its stored key, and the operator
    re-enters it. A test pins this
    (`TestOpenAICompat_KeyOnlyPutStaysUnderTheEgressGuard`).
- **The `search_index_dirty_backlog` metric is removed.** Nothing read it.
  The native index rebuild replaces the dirty-marker backlog (R26).
- **`POST /api/v1/ai/scans` answers 503** when no AI endpoint serves both
  author review and author discovery. This is HEAD's "pipeline not
  configured" check, done on the router. The kept AI status routes also
  answer 503 when there is no router (R8).
- **Derived index builds run while the executor is paused.** The memdb
  warmup, derived-index builds and `core.index.rebuild` are system upkeep
  that readiness needs, so pausing does not hold them. Pause still holds
  user-facing jobs (R24).
- **Prompt cache key and user tag are sent again.** Core's `TextRequest`
  carries `PromptCacheKey` and `User`, and the openai-compatible adapter
  sends them, so HEAD's prompt caching is kept (R28). Embedding requests
  have no user tag yet; that is filed as F7-09-EMBED-USER.
- **Deluge's default password is still "deluge".** When no password is
  stored, core's Deluge adapter logs in with "deluge", as HEAD did (R22).
  M6 writes no extra secret.
- **Upgrading is one-way.** M6 raises the books level. An older build
  refuses the flipped store with nothing written. Roll back with `make
  rollback-restore`, not a plain rollback.

### Fixed

#### F7-09 stage 5: the Google Books limit carry and CI fixes

- M6 carries HEAD's Google Books daily limits into the google-books
  instance. Before this fix the instance fell back to the adapter's default
  of 1000/800 whatever the operator had set (R32).
- The last `metadata.Sources()` readers read from the installed providers:
  the per-provider search semaphore and the marketplace question key. The
  `provider_throttle:` and `provider_daily_budget:` store methods are
  deleted. Their key families are documented as retired, and M6 drains them.
