### Removed

- F5-18 step 5: under the tasks flip, HEAD's 31 run and task routes are no
  longer registered and answer 404: the v3 ops API (`/api/v3/ops/*`), the v2
  operation records, the op-def catalog, the operator pause,
  `/api/v1/tasks*`, and the maintenance-window run and status. Core's
  `/api/core/v1/tasks` routes replace them. `PUT
  /api/v1/maintenance-window/config` stays.

### Changed

- The cutover reach oracle and the handler-refusal tests now send R0's task
  starts and approvals to core's task routes. They found that core's start
  route has no `scan.trigger` floor: the task-start co-requirement (option c)
  must land before the flip ships.
