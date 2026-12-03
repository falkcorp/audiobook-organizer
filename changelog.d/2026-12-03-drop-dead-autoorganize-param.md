### Removed

- `OrganizeHandler` no longer carries the `autoOrganize` flag or the matching `NewOrganizeHandler` parameter. Nothing read it since the importer state and auto-organize fix (#5170); the scan's auto-organize hook reads the live setting itself.
