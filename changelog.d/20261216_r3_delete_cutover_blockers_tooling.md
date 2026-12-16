### Removed

- R3: the R2 deploy-day cutover-blockers tooling is gone: `deploy/owner/cutover-blockers-{list,apply}.sh`,
  `deploy/owner/install-step0-helpers.sh`, `scripts/cutover_blockers_offhost.py`, the
  `cutover-blockers-{list,apply}` root helpers and their sudoers lines, and the
  `make cutover-blockers-list/apply` targets. Since the R3 upgrade floor no store can reach them
  (a pre-flip store is refused at open). Core's generic `storage cutover-blockers` command stays.
