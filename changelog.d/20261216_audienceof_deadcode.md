### Fixed

#### Main's red deadcode ratchet

Removed `handlers.AudienceOf`, which nothing called: the web API's audience
middleware resolves the caller's audience for every book read.
