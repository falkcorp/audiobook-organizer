### Changed

#### Docs that link the private `infra-docs` repo now point at `jdfalk/infra-docs`

`infra-docs` moved from the `falkcorp` org to the `jdfalk` account on
2026-12-20 so the org can drop to GitHub Free. The public repos stay in
`falkcorp` and keep the merge queue. The current docs, plans and runbooks that
send readers to `falkcorp/infra-docs` now name `jdfalk/infra-docs`. GitHub
redirects the old URL, but only while that org name stays unused. Historical
records (`CHANGELOG.md`, `docs/archive/`, the org-migration scripts and the task
state JSON) keep the old name on purpose.
