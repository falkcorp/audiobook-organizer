### Removed

- `OrganizeHandler` no longer carries the `autoOrganize` flag or the matching `NewOrganizeHandler` parameter. It was never read: the field was write-only from its creation (6090c4629b); the scan's auto-organize hook reads the live setting itself.
