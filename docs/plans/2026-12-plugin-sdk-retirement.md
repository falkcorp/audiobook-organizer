<!-- file: docs/plans/2026-12-plugin-sdk-retirement.md -->
<!-- guid: 3a2b35e5-43b2-41b1-89cc-7756dd37ef50 -->

# Retiring the books plugin SDK

At 8c7233184, 224 Go files import the package. Keep compatibility until
the owner confirms whether external Go plugins need a deprecation release.
This proposal changes no runtime behavior.

## Buildable sequence

1. **Freeze the surface, half a day.** Snapshot the import list in a test,
   reject new consumers and retain sdkguard. Check downstream modules and
   generated mocks. Plugin and DisableMode have no direct users. Retire them
   with their constants and unused error sentinels only after downstream review.
2. **Extract books helpers, one day.** Move Progress, NewProgress and
   ProgressSink to internal/operations/progress. Preserve Start, Step, StepN,
   Finalize, Done, N and Total together, including zero-item and rounding tests.
   Move PageBooks and BookStore to internal/books/bookpage with full Pebble
   reads, cancellation and watchdog keepalive tests. Keep SDK aliases and
   forwarding functions until consumers switch. Both interfaces are used by
   signatures even where the direct count is zero.
3. **Move adapters, two days.** Replace the three Registry uses with local
   consumer interfaces for registration and enqueue. Keep OperationDef,
   Reporter, EnqueueOption, WithParent, Capability, Priority, ResumePolicy,
   Resource, PreviewSpec, EventSubscription and their constants as explicit
   internal/operations/registry imports at legacy boundaries. These aliases
   duplicate existing types. Move one plugin family per compiling commit.
   Use public core tasks for F5 execution, the public F7 integration registry
   for discovery and the F3 facade for config. Keep books permissions and
   storage on the app side. Preserve event delivery and actor propagation.
   Remove unused Bus, ActorMode, Phase, LivenessMode, WithActor and WithPriority
   exports with the shim. Liveness constants still have users.
4. **Remove the shim, one day.** Require zero imports across tests, tools and
   build tags. Remove sdkguard and callers together once internal/arch covers
   forbidden dependencies on the new packages. Recompute layerOf, remove
   the SDK entry and reconcile exception and reject any cycle. If a workflow
   needs a required-check change, split that change for owner review.
   Run make deadcode and regenerate any shrinking baseline with the repository
   generator only. Never edit scripts/deadcode-baseline.txt manually.

Run check-commits-build, package tests and the architecture suite at each
boundary. Revert the latest consumer batch if it breaks compatibility.
The TODO.md SeriesRefCounts guard belongs behind a narrow books store method
on OpsStore. Keep the trashed-version case open until a regression test passes.
Keep SDKGUARD-LEAK closed and retain its dependency protections. Historical
coverage and formatting notes confer no exemption. Keep Pebble metric names
and namespace unchanged.

## Persistence checks

Neither command found a direct SDK reference at this revision.

```sh
git grep -n pkg/plugin/sdk 8c7233184 -- internal/books/store
git grep -n pkg/plugin/sdk 8c7233184 -- '*codec*.go'
```

Aliases retain registry identity. Before removing concrete types, inspect gob
registrations, reflection and JSON discriminators. Decode pre-change ledger
fixtures and compare re-encoded params, checkpoint fields, operation IDs,
task kinds, priorities and resource strings. Replay queued and resumed work
on fixtures. Stop for separate migration review if stored names change.

## Direct import inventory

Counts include tests and tagged sources. A file counts once per selector.
Methods on inferred receivers travel with Progress and are outside these
package selector counts. Re-run from the checkout root with Python 3.
Check import aliases again when refreshing the revision.

```python
import subprocess as sp,re,collections as c,pathlib
root='8c7233184'
def git(*args):return sp.check_output(['git',*args],text=True)
files=git('grep','-lE','^[[:space:]]*(sdk[[:space:]]+)?"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"$',root,'--','*.go').splitlines()
counts=c.defaultdict(c.Counter)
for spec in files:
 s=git('show',spec)
 pkg=spec.split(':')[1].rsplit('/',1)[0]+' ('+re.search(r'^package (\w+)',s,re.M)[1]+')'
 s=re.sub(r'//[^\n]*|/\*.*?\*/','',s,flags=re.S)
 for sym in set(re.findall(r'\bsdk\.(\w+)',s)):counts[sym][pkg]+=1
print(len(files))
for sym,d in sorted(counts.items()):print('|',sym,'|',sum(d.values()),'|',', '.join(f'{k} ×{v}' for k,v in sorted(d.items())),'|')
```

| Export | Files | Import directories and Go packages |
|---|---:|---|
| ActorMode, Bus, DisableMode, LivenessMode, Phase, Plugin | 0 each | None |
| BookStore, ProgressSink | 0 each | Used indirectly through function signatures |
| WithActor, WithPriority | 0 each | None |
| CapFilesExecute | 3 | internal/plugins/acoustid (acoustid) ×1, internal/plugins/maintenance (maintenance) ×2 |
| CapFilesRead | 18 | internal/plugins/acoustid (acoustid) ×1, internal/plugins/deluge (deluge) ×1, internal/plugins/maintenance (maintenance) ×16 |
| CapFilesWrite | 11 | internal/plugins/deluge (deluge) ×1, internal/plugins/maintenance (maintenance) ×10 |
| CapLibraryRead | 111 | internal/plugins/acoustid (acoustid) ×2, internal/plugins/dedup (dedup) ×6, internal/plugins/deluge (deluge) ×1, internal/plugins/maintenance (maintenance) ×101, internal/plugins/metafetch (metafetch) ×1 |
| CapLibraryWrite | 96 | internal/plugins/acoustid (acoustid) ×2, internal/plugins/dedup (dedup) ×6, internal/plugins/deluge (deluge) ×1, internal/plugins/maintenance (maintenance) ×85, internal/plugins/metafetch (metafetch) ×2 |
| CapNetworkAudible | 3 | internal/plugins/maintenance (maintenance) ×2, internal/plugins/metafetch (metafetch) ×1 |
| CapNetworkGeneric | 4 | internal/plugins/deluge (deluge) ×1, internal/plugins/maintenance (maintenance) ×3 |
| CapNetworkOpenAI | 4 | internal/plugins/dedup (dedup) ×1, internal/plugins/maintenance (maintenance) ×3 |
| CapSubprocessSpawn | 4 | internal/plugins/acoustid (acoustid) ×1, internal/plugins/maintenance (maintenance) ×3 |
| Capability | 103 | internal/plugins/acoustid (acoustid) ×1, internal/plugins/dedup (dedup) ×1, internal/plugins/deluge (deluge) ×1, internal/plugins/maintenance (maintenance) ×99, internal/plugins/metafetch (metafetch) ×1 |
| EnqueueOption | 11 | internal/importer (importer) ×2, internal/plugins/dedup (dedup) ×4, internal/plugins/maintenance (maintenance) ×4, internal/plugins/maintenance (maintenance_test) ×1 |
| EventSubscription | 1 | internal/plugins/deluge (deluge) ×1 |
| LivenessManual | 60 | internal/plugins/acoustid (acoustid) ×1, internal/plugins/dedup (dedup) ×3, internal/plugins/deluge (deluge) ×1, internal/plugins/maintenance (maintenance) ×54, internal/plugins/metafetch (metafetch) ×1 |
| LivenessNone | 7 | internal/plugins/maintenance (maintenance) ×7 |
| LivenessRunItems | 45 | internal/plugins/acoustid (acoustid) ×1, internal/plugins/dedup (dedup) ×1, internal/plugins/deluge (deluge) ×1, internal/plugins/maintenance (maintenance) ×41, internal/plugins/metafetch (metafetch) ×1 |
| NewProgress | 11 | internal/plugins/dedup (dedup) ×1, internal/plugins/maintenance (maintenance) ×8, internal/scheduler (scheduler) ×1, internal/server (server) ×1 |
| OperationDef | 126 | internal/importer (importer) ×2, internal/plugins/acoustid (acoustid) ×2, internal/plugins/dedup (dedup) ×6, internal/plugins/deluge (deluge) ×2, internal/plugins/maintenance (maintenance) ×111, internal/plugins/maintenance (maintenance_test) ×1, internal/plugins/metafetch (metafetch) ×2 |
| PageBooks | 1 | internal/plugins/maintenance (maintenance) ×1 |
| PreviewSpec | 69 | internal/plugins/acoustid (acoustid) ×1, internal/plugins/dedup (dedup) ×1, internal/plugins/deluge (deluge) ×1, internal/plugins/maintenance (maintenance) ×65, internal/plugins/metafetch (metafetch) ×1 |
| Priority | 5 | internal/plugins/maintenance (maintenance) ×4, internal/plugins/metafetch (metafetch) ×1 |
| PriorityHigh | 11 | internal/plugins/acoustid (acoustid) ×1, internal/plugins/dedup (dedup) ×1, internal/plugins/maintenance (maintenance) ×8, internal/plugins/metafetch (metafetch) ×1 |
| PriorityLow | 97 | internal/plugins/acoustid (acoustid) ×1, internal/plugins/dedup (dedup) ×1, internal/plugins/deluge (deluge) ×1, internal/plugins/maintenance (maintenance) ×93, internal/plugins/metafetch (metafetch) ×1 |
| PriorityNormal | 15 | internal/plugins/dedup (dedup) ×1, internal/plugins/deluge (deluge) ×1, internal/plugins/maintenance (maintenance) ×11, internal/plugins/metafetch (metafetch) ×2 |
| Progress | 7 | internal/plugins/dedup (dedup) ×4, internal/plugins/maintenance (maintenance) ×3 |
| Registry | 3 | internal/importer (importer) ×1, internal/plugins/dedup (dedup) ×1, internal/plugins/maintenance (maintenance) ×1 |
| Reporter | 158 | internal/plugins/acoustid (acoustid) ×6, internal/plugins/dedup (dedup) ×7, internal/plugins/deluge (deluge) ×2, internal/plugins/maintenance (maintenance) ×139, internal/plugins/metafetch (metafetch) ×3, internal/reconcile (reconcile) ×1 |
| ResAuthors | 8 | internal/plugins/maintenance (maintenance) ×8 |
| ResBookFiles | 18 | internal/plugins/acoustid (acoustid) ×2, internal/plugins/dedup (dedup) ×1, internal/plugins/deluge (deluge) ×2, internal/plugins/maintenance (maintenance) ×13 |
| ResBooks | 27 | internal/plugins/acoustid (acoustid) ×2, internal/plugins/dedup (dedup) ×1, internal/plugins/maintenance (maintenance) ×23, internal/plugins/metafetch (metafetch) ×1 |
| ResFingerprintIndex | 1 | internal/plugins/dedup (dedup) ×1 |
| ResSeries | 6 | internal/plugins/maintenance (maintenance) ×6 |
| Resource | 37 | internal/plugins/acoustid (acoustid) ×2, internal/plugins/dedup (dedup) ×1, internal/plugins/deluge (deluge) ×2, internal/plugins/maintenance (maintenance) ×31, internal/plugins/metafetch (metafetch) ×1 |
| ResumeAsk | 6 | internal/plugins/dedup (dedup) ×1, internal/plugins/maintenance (maintenance) ×5 |
| ResumeDrop | 11 | internal/plugins/dedup (dedup) ×1, internal/plugins/maintenance (maintenance) ×10 |
| ResumePolicy | 8 | internal/plugins/acoustid (acoustid) ×1, internal/plugins/dedup (dedup) ×1, internal/plugins/deluge (deluge) ×1, internal/plugins/maintenance (maintenance) ×4, internal/plugins/metafetch (metafetch) ×1 |
| ResumeRequeue | 86 | internal/plugins/acoustid (acoustid) ×3, internal/plugins/dedup (dedup) ×8, internal/plugins/deluge (deluge) ×2, internal/plugins/maintenance (maintenance) ×71, internal/plugins/metafetch (metafetch) ×2 |
| ResumeRestart | 51 | internal/plugins/acoustid (acoustid) ×2, internal/plugins/dedup (dedup) ×6, internal/plugins/deluge (deluge) ×2, internal/plugins/maintenance (maintenance) ×39, internal/plugins/metafetch (metafetch) ×2 |
| WithParent | 1 | internal/plugins/dedup (dedup) ×1 |
