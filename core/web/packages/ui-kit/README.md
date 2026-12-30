<!-- file: core/web/packages/ui-kit/README.md -->
<!-- guid: 11bdeb76-f56d-4c40-9a18-4e3203fdca33 -->

# @mediacore/ui-kit

The theme and presentational components shared by every [mediacore](../../../docs/README.md) app and its
modules. It has no data fetching and no app state: anything that talks to the server lives in
`@mediacore/shell`.

Versioned in lockstep with the Go module `github.com/falkcorp/mediacore` and the other `@mediacore/*`
packages: always the same `X.Y.Z`.

## Contents

| Export | What it is |
| --- | --- |
| `createMediaTheme`, `basePalettes`, `MODE_ATTRIBUTE` | The MUI theme factory and its light and dark palettes. |
| `themeBootScript` | The inline script that applies the saved color mode before first paint. |
| `contrastRatio`, `contrastFindings`, `AA_NORMAL` | WCAG contrast helpers. |
| `useKeyboardShortcuts` | Go-to chords (`g` then a key) and other shortcuts. |
| `DataState`, `BlockingPage` | Loading, empty, error and ready states for a page or panel. |
| `useContextMenu`, `ContextMenu`, `ContextMenuHint` | Right-click menus: the hook decides whether and where, the caller supplies the items. |
| components, hooks | The shared building blocks the shell and modules render. |

Peer dependencies: React 19, MUI 9 with Emotion, and React Router 8.

## License

Apache-2.0 once published from the `falkcorp/mediacore` repository.
