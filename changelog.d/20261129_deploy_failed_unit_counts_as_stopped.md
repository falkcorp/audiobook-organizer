### Fixed

- Deploy day: after a boot that refuses with exit 78, the owner can stop the service and run `cutover-blockers list`/`apply`. That boot leaves the unit `failed`, and a stop does not clear `failed`, so `service-stop` (the owner script and `make service-stop`) used to wait for `inactive` until it timed out, and the cutover-blockers helper and owner scripts refused a `failed` unit. Both now count `inactive` and `failed` as stopped. They still refuse `active`, `activating` (which includes a unit waiting out `Restart=`), `deactivating`, `reloading` and any state they cannot read.
