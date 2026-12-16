<!-- file: core/README.md -->
<!-- guid: b8e5720f-4766-4dc9-9768-a724590dfc27 -->

# mediacore

`github.com/falkcorp/mediacore` is an engine for self-hosted media apps: identity and permissions, config,
an embedded store with migrations, tasks and schedules, events, metrics, logging, backup, health, an
updater, HTTP routing with OpenAPI, and a React shell. An app is a `main` package that boots core with its
own modules. The audiobook organizer is the first app built on it.

Status: **v0**, developed inside the audiobook organizer repository and moving to its own repository.
The API can still change between minor versions.

- **[Builder guide](docs/README.md)**: write a module or an app.
- **[Reference](docs/reference/README.md)**: every config key, permission, storage owner, task kind,
  event topic, metric and route core registers (generated).
- **[Example app](examples/hello)**: the smallest complete app.
- **Web packages**: [`@mediacore/shell`](web/packages/shell/README.md),
  [`@mediacore/api-client`](web/packages/api-client/README.md),
  [`@mediacore/ui-kit`](web/packages/ui-kit/README.md).

```sh
make ci          # the merge gate
make coredoc     # regenerate docs/reference after changing a registration
```
