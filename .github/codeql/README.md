<!-- file: .github/codeql/README.md -->
<!-- version: 2.0.0 -->
<!-- guid: 303b26f9-5786-4834-906e-ad57c12ff434 -->
<!-- last-edited: 2026-12-05 -->

# CodeQL configuration and sanitizer models

| Path | What it is |
| --- | --- |
| `codeql-config.yml` | Go analysis config (`security-extended`, path ignores, query filters). `.github/workflows/codeql.yml` passes it as `config-file`. |
| `extensions/go-sanitizers/` | A CodeQL **model pack**: Models-as-Data rows that declare this repo's path sanitizers to `codeql/go-all`. |

## How the model pack is loaded

The CodeQL CLI adds every model pack under `.github/codeql/extensions/` to a
code-scanning analysis on its own (it does this while processing the
code-scanning config, during `database init`). Nothing in the workflow or the
config names the pack. You can see it worked in a database: the rows are copied
to `<db>/temp/extension-pack/extensions/go-sanitizers/`.

**It did not load before 2026-12-05.** The pack used to sit at `.github/codeql/`
with `dependencies:` instead of `extensionTargets:`, and the config listed it
under `packs:` by path. Every CodeQL run logged
`Invalid CodeQL pack specification: '.github/codeql'. Ignoring.`, and the CLI
calls a pack with no `extensionTargets` "unused". So none of the sanitizer rows
ever reached an analysis, and the path-injection alerts they were written to
clear stayed open. A model pack needs exactly: `library: true`, no
`dependencies`, `extensionTargets: {codeql/go-all: '*'}`, `dataExtensions`.

## What the models declare

`extensions/go-sanitizers/models/path-sanitizers.model.yml`:

- `barrierModel` (the return value is safe): `library.SafeJoin`, `SecureJoin`,
  `Join` + `SafePath.String`, `CleanAbsolutePath`, `SanitizeFilename`,
  `ReportPathNotify`, `LedgerPathNotify` (core module,
  `github.com/falkcorp/mediacore/library`); `fileops.ValidateUserPath`;
  `metadata.CoverPathForBook`.
- `barrierGuardModel` (the argument is safe where the call returned true):
  `library.WithinRoot`, `fileops.IsAllowedPath`, `fileops.isAllowedPath`.

Only declare a function whose result is safe on **every** caller's path. A
string-shape check that a later step relies on (for example
`providerhttp.ValidateURL`, whose real SSRF control is the dial-time address
check in the transport) must not be modelled as a sanitizer: it would bless a
caller that validates the URL and then uses a plain `http.Client`.

## Why `go/log-injection` is filtered out

Every production log record ends in the standard library's `slog.TextHandler`
or `slog.JSONHandler` (`core/log/logging.go`, `internal/logger/stdout_default.go`).
Both quote or escape `\n`, `\r` and other control characters in the message and
in every attribute, so a value cannot forge a log line. The legacy
`logger.StandardLogger` also runs `sanitizeLogLine` before handing a record on.
CodeQL models every `*slog.Logger` call as a sink and has no hook for this: its
Go log-injection library has no Models-as-Data barrier kind, so the only ways to
quiet it are a dismissal per call site or this filter. On 2026-12-05 all 170
open alerts were checked against that and every one was a `*slog.Logger` call
(plus one `log.Fatalf` in an operator CLI under `tools/`).

If you add a log sink that does **not** go through slog's stdlib handlers (a
raw `fmt.Fprintf` to a log file, a custom `slog.Handler` that writes
`Record.Message` unescaped), sanitize with `logger.SanitizeLogValue` and
revisit this filter.

## Adding a sanitizer

1. Confirm the function rejects or neutralises every unsafe input, not just most.
2. Add a row: `[package, type, subtypes, name, signature, ext, output-or-input, (accepting value,) kind, provenance]`.
   Kinds: `path-injection`, `request-forgery`, `html-injection`, `sql-injection`, `command-injection`, ...
3. Verify locally (below) that the alert you expect goes away and nothing else does.

## Local verification

```bash
codeql database create /tmp/abk-db --language=go \
  --command='bash -c "go build ./... && make build-modules"'
codeql database analyze /tmp/abk-db \
  "$(dirname "$(codeql resolve queries codeql/go-queries | head -1)")/Security/CWE-022/TaintedPath.ql" \
  --additional-packs=.github/codeql/extensions \
  --model-packs=audiobook-organizer/go-sanitizers \
  --format=sarif-latest --output=/tmp/abk.sarif
```

`database create` without `--codescanning-config` does not pick up
`extensions/` by itself, hence the two pack flags. On 2026-12-05 (go-all 9.0.1)
the pack took local `go/path-injection` results from 33 to 15.
