### Fixed

- The interim diagnostics export reads auth-off from the method the executor stamped on the run (`auth_disabled`), not from the live auth mode. A run started by a person or an API key stays bound by its permission snapshot and its account's roles even if auth is switched off before it runs, and a run stamped `auth_disabled` holds what its stored snapshot holds (the off principal's checker has no AuthRequired or Sensitive scope, so those atoms stay out); this narrows HEAD, which held everything under auth-off. An actor whose user id names no account holds nothing.
