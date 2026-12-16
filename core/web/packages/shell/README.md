<!-- file: core/web/packages/shell/README.md -->
<!-- guid: c623fa33-4e32-425c-baa7-ce3038e54b07 -->

# @mediacore/shell

The browser shell of a [mediacore](../../../docs/README.md) app: sign-in, navigation, routing, settings,
realtime events, task progress and toasts. An app's web build is a `createShell` call over its modules;
each module fills the page, nav and settings-panel slots its Go manifest declared.

Versioned in lockstep with the Go module `github.com/falkcorp/mediacore`: use the same `X.Y.Z` for all
three `@mediacore/*` packages and the Go module.

## Install

```sh
npm install @mediacore/shell @mediacore/api-client @mediacore/ui-kit
npm install react react-dom react-router @mui/material @mui/icons-material @emotion/react @emotion/styled
npm install -D vite @vitejs/plugin-react @rolldown/plugin-babel babel-plugin-react-compiler
```

## Use

```ts
// vite.config.ts
import { defineConfig, mergeConfig } from 'vite';
import { mediacore } from '@mediacore/shell/vite';

export default mergeConfig(mediacore({ appId: 'hello' }), defineConfig({}));
```

```ts
// src/index.ts: one web module, generated manifest + the slots it fills
import { defineModule } from '@mediacore/shell';
import { manifest } from './manifest.gen'; // generated from the Go module's Manifest()

export const helloModule = defineModule(manifest, {
  routes: [{ id: 'greeting', path: 'greeting', lazy: () => import('./GreetingPage'), title: 'Greeting' }],
  nav: [{ id: 'hello', label: 'Hello', icon: WavingHandIcon, to: 'greeting', goKey: 'e' }],
  settingsPanels: [{ id: 'hello', label: 'Hello', lazy: () => import('./HelloSettings') }],
});

// src/main.tsx
import { createShell } from '@mediacore/shell';
createShell({ app: { id: 'hello', displayName: 'Hello' }, modules: [helloModule] }).mount('#root');
```

Every slot is keyed by the manifest's literal IDs, so an ID the Go manifest does not declare is a
compile error and the Go and web sides cannot drift.

## API

| Export | What it does |
| --- | --- |
| `createShell`, `defineModule` | Build the app from modules and mount it. |
| `useApi` | The typed core client and your module's client (`@mediacore/api-client`). |
| `useAuth`, `usePermission`, `useAction` | The signed-in user, permission checks, and actions gated by them. |
| `useTopic`, `useResync` | Subscribe to a realtime event topic; resync after a reconnect. |
| `useTask`, `useTaskError` | Start a task kind and follow its run. |
| `useToast` | Show a toast. |
| `SchemaForm` | A settings form driven by a config section's JSON schema. |
| providers, layout, pages | The shell's own building blocks, for apps that compose their own layout. |
| `@mediacore/shell/testing` | Render helpers for component tests. |
| `@mediacore/shell/vite` | `mediacore({ appId })`: the Vite preset (build ID, theme boot script, singletons). |

The working example is `core/examples/hello/web`. The builder guide is
[core/docs/README.md](../../../docs/README.md#the-web-ui).

## License

Apache-2.0 once published from the `falkcorp/mediacore` repository.
