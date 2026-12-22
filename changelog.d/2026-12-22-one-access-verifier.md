### Changed

- Cloudflare Access assertions are now judged in one place. The books module's own copy of the check on `/api/v1` and `/api/v3` is gone, so only core's Access extension admits a visitor, against one allow-list. The Audiobookshelf throttle charges the visitor's address through that same verifier.

### Fixed

- A request that carries a core API key (`mck_`) is recognised as a key request, as an imported `abk_` key already was, so a Cloudflare Access assertion on the same request never lends it a person's identity.
