<!-- file: core/web/packages/api-client/README.md -->
<!-- guid: 6912d880-19b0-47ce-ba2c-e35c31351c7c -->

# @mediacore/api-client

The fetch runtime and the typed client for a [mediacore](../../../docs/README.md) app's HTTP API. The
core client is generated from core's OpenAPI document (`core/openapi/core.json`) of the same version, so
its paths, parameters and responses are typed end to end. A module's client runs on the same runtime
over the module's own generated `paths`.

Versioned in lockstep with the Go module `github.com/falkcorp/mediacore` and the other `@mediacore/*`
packages: always the same `X.Y.Z`.

## Use

Inside a shell app, take the clients from `useApi()` (`@mediacore/shell`); the shell builds them with
the right base URL, build ID and sign-in redirect. Standalone:

```ts
import { createCoreClient, createModuleClient, readPageBuildId } from '@mediacore/api-client';
import type { paths as HelloPaths } from './generated/hello';

const core = createCoreClient({ buildId: readPageBuildId(), shell: false });
const { data, error } = await core.GET('/api/core/v1/modules');

const hello = createModuleClient<HelloPaths>(core, { operations: helloOperations });
```

Errors come back as RFC 9457 problem documents: `decodeProblem` and `isProblemResponse` read them.
`ApiAuthRedirectError` and `ApiTimeoutError` are the runtime's own failures. `checkBuild` and
`onStaleBuild` tell the page when the server has been upgraded under it.

## Generating

```sh
npm run generate         # regenerate src/generated from core/openapi/core.json
npm run generate:check   # fail when src/generated is stale (CI)
```

Regenerate whenever core's OpenAPI document changes (`go run ./examples/hello/cmd/hello openapi` writes it).

## License

Apache-2.0 once published from the `falkcorp/mediacore` repository.
