<!-- file: docs/system/r2-cutover-runbook.md -->
<!-- guid: f41a3172-cd47-4776-9adf-e478758564c7 -->

# R2 Cutover Runbook

This is the owner's procedure for taking an install to R2, the one-way cutover to the core platform, and for
keeping it or undoing it.

Placeholders, used everywhere below:

| Placeholder | Means |
|---|---|
| `<server>` | the production host, as your ssh config names it |
| `<abo-url>` | the service address you open in a browser |
| `<RC tag>` | the release candidate you deploy, for example `v0.240.0-rc.1` |
| `<archive>` | an archive file name |
| `<scratch>` | an empty directory you own, for example `~/r2-dryrun` |

**Two rules hold for the whole page.**

1. **No raw `sudo`.** Every privileged step goes through a `make` target that calls the root-owned rollback helpers
   (`deploy-release`, `rollback`, `rollback-restore`, `rollback-check`, `install-rollback-helpers`). If a step seems
   to need `sudo` and no target exists for it, stop: that is a gap, and the [gaps list](#known-gaps) names each one.
   The two steps you do on the server yourself, [P6](#p6-reinstall-the-rollback-helpers-owner-before-the-prod-copy-rehearsal) and Step 0 on Path B, have nothing to type: the agents put
   one script per step in `~/aorg-owner/` (source: `deploy/owner/`), run it with `--dry-run` first, and you run
   `bash ~/aorg-owner/<script>.sh`. On a host where no script is staged yet, one script you fetch yourself,
   `install-step0-helpers.sh`, stages the Step 0 scripts and runs P6 (see [P6](#p6-reinstall-the-rollback-helpers-owner-before-the-prod-copy-rehearsal)).
2. **Fixing forward is the default.** Going back after R2 has run throws away writes and brings back revoked
   credentials (see [Roll back](#roll-back)). Roll back only when R2 cannot be fixed in place.

Every step below has three parts: **Do** (the commands), **Check** (what you should see) and **Undo** (how to go
back from that step alone).

## Owner rules since 2026-12-12 (they replace the RC steps on Path A)

The production host is on Path A, and three owner decisions changed how its final day runs:

1. **No RC tags.** Releases are full releases only. Production runs `main`'s tip, built by the deploy pipeline in
   `falkcorp/infra-docs` (`deploy/audiobook-organizer/`), not a downloaded prerelease. On Path A, wherever this
   page says `<RC tag>`, read **the deployed commit**: the `main` commit the pipeline built.
2. **The rehearsal gate replaces P1, P2 and P7's "on that RC".** The pipeline refuses a build that raises a store
   level unless its tree is listed in `deploy/audiobook-organizer/rehearsed-trees.txt`, which only lists trees that
   passed a prod-copy rehearsal. The final R2 deploy is the F7-09 + F8-04b pair (#5324): tree
   `304acc547a164e9b02fe4d251c562138df1d017b`, rehearsal 1 PASS on 2026-12-13 (run `20261213T172630Z`).
3. **Deploys are automatic once the updater work lands.** Until then an agent requests each deploy, after the
   owner's go, with `deploy/audiobook-organizer/request-deploy.sh` in `infra-docs`.

Path B (an install still on the pre-freeze release) keeps the RC wording: it has no pipeline and no gate.

## What the F3-07 deploy already did (2026-11-22)

The production host has been migrated flip by flip. The F3-07 deploy on 2026-11-22 (settings into core, started
10:57 EST, health ready 11:28 EST) did these steps, so R2 records them and does not repeat them:

| Done on 2026-11-22 | How it was done | The check that proves it is still true |
|---|---|---|
| Env names renamed in `deploy/local.conf` to the new `ABO_*` names (20 renames, 3 true/false values, 3 comma lists turned into JSON lists, the allowed-emails list moved, `OAUTH_DEFAULT_ROLE` deleted). A copy of the old file was kept, mode 0600. | converted once by an agent, reviewed, then deployed | `make deploy-env-check` prints `deploy/local.conf sets no retired env name.` |
| `Makefile.local` switched to the helper recipes (`deploy` and `deploy-debug` install through `install-staged`). | merged from `Makefile.local.example` | `make deploy-env-check` prints `Makefile.local's deploy recipes go through the install-staged helper.` |
| The rollback helper bundle and its sudoers file installed on `<server>`. | you ran the installer on 2026-11-21 | `make rollback-check` lists the kept environment generations without a sudo error. |
| `host.conf` written beside the unit (the `ExecStart=` line with its flags, `WorkingDirectory=`, `MemoryMax=`, `TimeoutStopSec=`). | you ran a one-off script on 2026-11-21; the tracked target is now `make install-host-conf` (dry run, then `APPLY=1`; see [Known gaps](#known-gaps), closed list) | `ssh <server> systemctl show -p DropInPaths audiobook-organizer.service` lists `.../audiobook-organizer.service.d/host.conf`. |

What it taught us about boot time:

- **Boot 1 was killed by systemd.** The unit is `Type=notify` with a 5 minute start timeout, and the app asks for
  10 more minutes before each migration step. The store rewrite (M8) was one long step with no request inside it,
  so systemd killed the boot at 11:06:50, exactly 10 minutes after the last request. The restart resumed from its
  checkpoint; the rewrite then took 18.7 minutes and the boot finished.
- A stopgap drop-in (`TimeoutStartSec=infinity`) was added by an agent through the helper's copy rule so the
  second boot could finish. The real fixes are #4989 (merged: the rewrite asks for time as it makes progress) and
  #4991 (in review: every step before ready asks for time). The next helper deploy re-renders the drop-ins
  **without** the stopgap, which is safe once both fixes are in the binary.
- `DEPLOY_READY_TIMEOUT` was 4200 seconds (70 minutes) for that deploy, set in `Makefile.local`. That number is
  for the F3-07 boot only. A first boot from the pre-freeze release (Path B) runs every migration at once and takes
  longer, and it has not been measured on production-shaped data ([gap 3](#known-gaps)).

## Before you start: preconditions

Do not start until each line holds. P1, P2 and P7 are checked by the agents; on Path A their state is in the table
after this one.

| # | Precondition | Where you see it |
|---|---|---|
| P1 | The `<RC tag>` you will deploy contains #4989 and #4991 (start-timeout fixes) and every R2 PR, R2-01 included. | Path A: the table below; Path B: the agents, before the deploy |
| P2 | The start-deadline rehearsal check passed on that RC: the rehearsal boots it under systemd's start-timeout rule and `start_deadline_held` must be PASS. | Path A: the table below; Path B: the agents, before the deploy |
| P3 | The stopgap is gone: the unit has a finite start timeout again. | `ssh <server> systemctl show -p TimeoutStartUSec audiobook-organizer.service` prints `TimeoutStartUSec=5min`, not `infinity`. If it still says `infinity`, the last deploy predates the fixes: tell the agents before going on. |
| P4 | Enough free space for R2's first boot (it may take a checkpoint and rewrite ranges). | `ssh <server> df -B1 --output=avail <db parent dir>` must be larger than `ssh <server> du -sb <db dir>`. If not, free space first, or the boot halts before it writes anything. |
| P5 | The rollback helpers answer. | `make rollback-check` prints the generations list (no `sudo` password prompt, no refusal). |
| P6 | The rollback helpers are reinstalled with the export and cutover-blockers helpers (and their sudoers lines), an `export_dir`, and the `ABO_CORE_PATHS_STATE_DIR` offline environment, and the Step 0 owner scripts are in `~/aorg-owner/`. **Do it before the prod-copy rehearsal**, not only before Step 7, and in any case before the deploy: a first boot that refuses with exit 78 has no Step 0 list/apply path without it, and `make rollback-restore` fails on the flipped host. You run one script: [P6 below](#p6-reinstall-the-rollback-helpers-owner-before-the-prod-copy-rehearsal). | The script ends with `done: the Step 0 helpers are in place`, after P6's `done: P6 is in place` and an `ok:` line for each of its checks. `ssh <server> cat /etc/audiobook-organizer/rollback.conf` shows the same: an `export_dir =` line and `ABO_CORE_PATHS_STATE_DIR=` in the `offline_env =` line, and no `ABK_STATE_DIR`. |
| P7 | The prod-copy rehearsal's first-stop check passed on that RC: after the cutover and [Step 4's compaction](#step-4-deploy-the-rc), the first stop finished inside the shutdown budget with a clean exit, and the time was measured. | Path A: the table below; Path B: the agents, before the deploy |

**Status on the production host, read 2026-12-05 (read-only, nothing changed).** The F4-08 deploy on 2026-12-02
already did P6, and the host is still on Path A:

| # | State on 2026-12-05 | Evidence |
|---|---|---|
| P1, P2, P7 | superseded on Path A by the rehearsal gate ([owner rules](#owner-rules-since-2026-12-12-they-replace-the-rc-steps-on-path-a)); status on 2026-12-13 below | rehearsal 1 of the F7-09 + F8-04b pair |
| P3 | holds | `TimeoutStartUSec=5min`; drop-ins are `host.conf`, `local.conf`, `pprof.conf` only (no stopgap) |
| P4 | not proved | the books filesystem has 3.0 TB free (94% used); the store's own size needs the service user's read, which the owner's account does not have without a password. Run `sudo du -sb <db dir>` once before Step 4 |
| P5 | holds as far as sudoers shows | `sudo -n -l` grants `inflight-probe`, `restore-offline`, `install-staged`, `unit-type`, `checkpoint-record` without a password |
| P6 | **done 2026-12-02 09:41** | `~/aorg-owner/p6-before/complete` exists; `rollback.conf` has `export_dir = /home/<owner>/aorg-owner/export` and `offline_env = HOME=… ABO_CORE_PATHS_STATE_DIR=…`; sudoers grants `export-keyring`, `export-install-secrets`, `cutover-blockers-list`, `cutover-blockers-apply`. The staged scripts in `~/aorg-owner/` are pinned at `6185c78fa`; rerun P6 with the R2 RC's commit only if its helper bundle differs |

**P1, P2 and P7 on 2026-12-13 (Path A, the final deploy is #5324).**

| # | State | Evidence |
|---|---|---|
| P1 | holds once #5324 merges: F3-07, F4-08, F5-18, F6-03 and F8-04a are on `main` and deployed, and #5324 carries F7-09 and F8-04b | `main`'s history; `rehearsed-trees.txt` lists #5324's tree |
| P2 | holds: the candidate reached READY in 37.5 s on the prod copy under load (40.0 s for the second boot), inside the unit's 5 min start timeout | rehearsal 1 results note |
| P7 | partly: the rehearsal's second boot after a clean stop passed, but the first stop's time was not recorded separately. [Step 4's compaction](#step-4-deploy-the-rc) still runs before the first stop | rehearsal 1 results note |

R1-27's owner action (`host.conf` and the root-owned rollback helpers) is also done: `host.conf` has been in place
since 2026-11-21 and no `Environment=` line is left in it. The owner's Mac has no `deploy/host.conf` copy, so
`make install-host-conf` cannot be rerun from there until the server's file is copied back (only needed if
`host.conf` ever has to change).

### P6: reinstall the rollback helpers (owner, before the prod-copy rehearsal)

Why it comes before the rehearsal: the flipped binary refuses `ABK_STATE_DIR` in every offline command, and the
rollback helpers' current `rollback.conf` sets exactly that name. Until this reinstall runs, `make rollback-restore`
and `make rollback-restore RELEASE=<tag>` fail on the production host (the restore and the release fetch both run the
flipped binary with that environment), and so would `make export-keyring`. A rollback you cannot run is no rollback,
so this is done first, not discovered at Step 7.

**Do.** On the deploy host, as yourself (never with `sudo`), with `<SHA>` the full 40-character commit you are
deploying:

```bash
[ -d ~/aorg-owner/src/.git ] || git clone -q --filter=blob:none https://github.com/falkcorp/audiobook-organizer.git ~/aorg-owner/src
git -C ~/aorg-owner/src fetch -q origin main
git -C ~/aorg-owner/src show origin/main:deploy/owner/install-step0-helpers.sh > ~/aorg-owner/install-step0-helpers.sh
bash ~/aorg-owner/install-step0-helpers.sh --pin <SHA> --dry-run
bash ~/aorg-owner/install-step0-helpers.sh --pin <SHA>
```

`install-step0-helpers.sh` (source: `deploy/owner/install-step0-helpers.sh`) checks out `<SHA>` in
`~/aorg-owner/src` (on `origin/main`, no local changes), copies that commit's `service-stop.sh`, `service-start.sh`,
`cutover-blockers-list.sh`, `cutover-blockers-apply.sh` and `r2-p6-reinstall.sh` (its pinned commit set to `<SHA>`)
into `~/aorg-owner/` (mode 0700; a symlink or a non-file in their place is refused before anything is copied), and
then runs `r2-p6-reinstall.sh`. With `--dry-run` it runs P6's own dry run, which does everything except the `sudo`
install. It does not copy `r2-p6-undo.sh`, whose pinned commit is the bundle installed before P6 (see Undo below).
Already staged? `bash ~/aorg-owner/r2-p6-reinstall.sh` alone is the same P6.

P6 asks for your `sudo` password once, because the installer runs as root. In order, it:

1. checks out the pinned commit in `~/aorg-owner/src` and refuses a commit that is not on `origin/main` or a
   checkout with local changes;
2. makes `~/aorg-owner/export` (the new `export_dir`: yours, mode 0700, never a symlink);
3. reads every other value (`bin`, `db`, `unit`, `service_user`, `state_dir`, `archive_dir`, `stage_bin`,
   `stage_local_conf`, and `checkpoint_dir` and `service_group` when set) from the host's current
   `/etc/audiobook-organizer/rollback.conf`, and refuses a value with a character it will not pass on;
4. prints the installer's own dry run (every change, nothing changed);
5. asks for your sudo password, then saves what the install replaces, once, in `~/aorg-owner/p6-before/` (mode
   0700): the sha256 of **every file** in the helper directory (the helper, the stubs and the unit template), a
   copy of `rollback.conf`, and the text of `sudo -n -l`. It refuses to go on if that listing has no `restore-offline`
   line (an empty one proves nothing later). A rerun keeps the first save, and a dry run saves nothing;
6. runs the install with `REPLACE_CONF=1` and
   `--offline-env 'HOME=<state_dir> ABO_CORE_PATHS_STATE_DIR=<state_dir>'`, then checks the result.

`REPLACE_CONF=1` is why the script works where a bare reinstall does not: without it the installer leaves a
`rollback.conf` that differs from the one it renders alone (and says so), so `export_dir` and the new `offline_env`
never land. It is safe to run again: every step checks before it acts and the installer is idempotent.

The state directory is named only as `ABO_CORE_PATHS_STATE_DIR`. That works with a pre-flip binary only because the
production host's `state_dir` is the compiled default, `/var/lib/audiobook-organizer`: a pre-flip build refuses
(fail-closed, "core's state directory ... is not ABO's ...") when that variable differs from its own state directory,
so on any other `state_dir` a pre-flip binary refuses. The release fetch (`make rollback-restore RELEASE=<tag>`)
handles both generations on its own. See Known gap 4.

**Check:** the script prints these lines and ends with `done: P6 is in place`. If any check does not hold it
prints a line starting `MISSING:` or `WRONG:`, ends with `FAILED:` and exits non-zero: send that output to the
agents.

- `ok: rollback.conf has export_dir = <home>/aorg-owner/export` (the script prints your home directory expanded)
- `ok: offline_env names ABO_CORE_PATHS_STATE_DIR only`
- one `ok: sudoers grants <helper> with no arguments` for each of `export-keyring`, `export-install-secrets`,
  `cutover-blockers-list` and `cutover-blockers-apply`

Afterwards the agents run `make rollback-check`, which must still list the generations.
`make export-install-secrets` is not the check: it ignores the offline environment, so it passes while Step 7 would
fail.

**Undo:** the agents put `r2-p6-undo.sh` (source: `deploy/owner/r2-p6-undo.sh`) in `~/aorg-owner/`, run it with
`--dry-run`, and you run:

```bash
bash ~/aorg-owner/r2-p6-undo.sh
```

Its pinned commit is the one whose helper bundle is installed on the host **when P6 runs**, not the one P6
installs, and not necessarily the commit deployed before P6 (the bundle is installed by hand, so it can lag the
deploy). The installer renders the bundle of the checkout it runs from, so the previous bundle can only be put back
from the commit it came from. The script does not trust the pin: it refuses, before any `sudo` and under `--dry-run`
too, unless **every file** P6 hashed has the same sha256 in its checkout (the helper and the stubs under
`deploy/rollback-helpers/`, the unit template `deploy/audiobook-organizer.service`), and it names each file it
checked. It also refuses a saved list that does not end in a newline or that does not name exactly the files the
bundle at the PIN installs (a list cut short would leave a file unchecked). The helper alone is not enough: the helper is byte-identical across commits whose unit template differs
(`1f5a8d1a7` carries a template with retired environment names that the flipped binary refuses at boot, and its
helper is the same as at `d547462ff` and `fca0a6729`). **The PIN range verified for this is
`d547462ff..fca0a6729`**; a PIN outside it is refused unless every file matches. Then it re-runs the installer with
`--offline-env 'HOME=<state_dir> ABK_STATE_DIR=<state_dir>'` given explicitly (the helper accepts `HOME`, `ABK_*` and
`ABO_*` names and refuses only `ABK_STATE_DIR` together with an `ABO_` state directory), leaves out `--export-dir`,
reads the host's other values from `rollback.conf` the way P6 does, and uses `REPLACE_CONF=1` (the new
`rollback.conf` differs from the one the old bundle renders). Afterwards it removes `~/aorg-owner/export` if it is
empty (it says so and leaves it when it is not) and checks: every installed file has the sha256 P6 saved (a
difference prints `the installed files do not match` and fails the run), `rollback.conf` has no `export_dir`, `offline_env` names
`ABK_STATE_DIR` and no `ABO_` token, `rollback.conf` is identical to the copy P6 saved, `sudo -n -l` no longer
grants the four helpers (their stubs stay on disk, ungranted), and the whole `sudo -n -l` listing is identical to
the one P6 saved (a difference is printed and fails the run). An empty `sudo -n -l` listing, or one without the
host's own `restore-offline` line, fails the run: it proves nothing. It ends
with `done: P6 is undone` and renames the save to `p6-before.undone-<UTC stamp>`, so a second P6 saves a fresh one;
after a success a rerun refuses (nothing left to put back), after a failure it is safe to run again.

The cost of the undo: `ABK_STATE_DIR` is back, which the flipped binary refuses, so `make rollback-restore` and
`make rollback-restore RELEASE=<tag>` fail again on the flipped host until P6 is run again.

## Which path are you on?

| You are on | Use |
|---|---|
| An install already migrated flip by flip, running a recent `main` build. **The production host is on this path.** | [Path A](#path-a-an-install-already-migrated-flip-by-flip) |
| Any other install, coming from the pre-freeze release (the tag in `ci/prefreeze_release.txt`) | [Path B](#path-b-an-install-coming-from-the-pre-freeze-release) |

Both paths use the same step numbers, Step 0 to Step 8, and both end at [Keep or roll back](#keep-or-roll-back).

## Path A: an install already migrated flip by flip

Earlier flip deploys spent most steps already. On the final day you **record** the spent ones and **do** Steps 1,
2, 3 (a check only), 4 and 7.

| Step | Where it was spent | What is left on the final day |
|---|---|---|
| Step 0, merges and identity rows | the F4-08 deploy (its boot refuses otherwise) | Record the counts from that deploy. |
| Step 1, off-host archive | none | **Do it.** |
| Step 2, dry run | each flip's rehearsal | **Do it.** It passes on Path A when it reports 0 pending steps and 0 quarantined rows (ruling O-1). |
| Step 3, env names | the F3-07 deploy, 2026-11-22 ([above](#what-the-f3-07-deploy-already-did-2026-11-22)) | **Check only**: later flips may retire more names. |
| Step 4, deploy | none | **Do it**, through the pipeline ([Path A's Step 4](#path-a-deploy-through-the-pipeline)). |
| Step 5, webhook receivers | the F7-09 deploy | Record. |
| Step 6, rules and dashboards | the F7-09 and F8-04a deploys | Record; reload only if R2 changed them since. |
| Step 7, keyring export | **not recorded as done** | **Do it** after the R2 boot. |
| Step 8, re-send invites | the F4-08 deploy | Record. |

**Ruling O-2:** there is no second M8 rewrite. Store files keep leftovers from rows the later steps (M3 to M6)
retired, and the R2 release note says so (05-storage §5S.3.12 and §5S.3.13).

Order on the final day: preconditions, Step 1, Step 2, Step 3, Step 4, Step 7, the [smoke run](#smoke-run), then
[Keep or roll back](#keep-or-roll-back). The step sections below are shared with Path B; where Path A differs, the
step says so.

## Path B: an install coming from the pre-freeze release

Do every step, in order, Step 0 to Step 8. This is the whole cutover on one first boot, so Step 4's boot is much
longer than the F3-07 boot. Step 0 stops the service and starts it again before Step 1; the site is down in between.

## The steps

### Step 0: merges and identity rows

**Do** (Path B; Path A records the F4-08 deploy's counts instead). Check the Users page for an account merge that
is still in progress. The cutover release neither imports nor changes one: its upgrade stops at that row and leaves
the store as it was. Whether the pre-freeze release can still finish or undo it has not been tested, so if the page
shows one, stop and tell the agents. Then list the identity rows the cutover cannot convert, and fix or delete each one. The command opens the live store offline, so the
service must be stopped first, and it runs as the service user. Each part below is one owner script (and one
`make` target for the agents); you type no `systemctl` and no `sudo`.

1. **Take a restore point first.** A `delete` has no tracked undo before Step 4 (see Undo below), so this is the
   only way back. With the service running, do Step 1's two actions now: press **Create Backup** in **Settings →
   Library** and copy the new archive off the host, then run `make export-install-secrets` (the key and
   `config.yaml` the archive cannot be restored without). Step 1 takes another archive later, after these fixes;
   this one is the restore point for Step 0 only. If every row you will touch is a `fix`, you can skip it: a `fix`
   is put back by applying the old value (Undo).
2. **Stop the service.** The helpers never stop or start it, and the scripts below refuse unless the unit is
   stopped: `inactive`, or `failed` (what a boot that refused with exit 78 leaves). You run:

   ```bash
   bash ~/aorg-owner/service-stop.sh
   ```

   It reads the unit name from `rollback.conf`, does nothing if the unit is already `inactive` or `failed`, and otherwise runs
   the one command the sudoers drop-in already grants (`sudo -n /usr/bin/systemctl stop <unit>`, no new line) and
   waits until the unit is `inactive` or `failed`: up to the unit's own `TimeoutStopUSec` plus 60 seconds, read from systemd, not a
   fixed number. The agents' equivalent is `make service-stop`. Both take a dry run
   (`--dry-run`, `DRY_RUN=1`). While the service is stopped the site is down.
3. **List.** You run:

   ```bash
   bash ~/aorg-owner/cutover-blockers-list.sh
   ```

   It prints each blocking row (its key, the step and the reason, never a value) and leaves two files, mode 0600, in
   `~/aorg-owner/blockers/<UTC stamp>/`: `aorg-cutover-blockers-<stamp>.txt`, the list, and, when something blocks,
   `aorg-cutover-blockers-<stamp>.json`, the rows **with their values**, which can be credential hashes. Keep the
   `.json` private. When nothing blocks it prints "No blocking rows: the cutover preflight is clean." and leaves
   only the `.txt`. The list is the **installed build's** view of the store; Step 2's dry run with the RC binary is
   the authority on what the cutover will refuse, so a clean list here does not replace it.

   Run `storage cutover-blockers list` only on the **stopped** store, as the service user (the script does both),
   and never on a snapshot: the read-only open still takes the store's lock.
4. **Decide each row.** Per key you choose `fix` (give the row a corrected value) or `delete` (remove the row and
   the rows that go with it). The agents write one request file per row, mode 0600, from the list and your choice
   (writing a file needs no `sudo`):
   `{"action":"fix","key":"<lowercase hex>","value":"<base64>"}` or `{"action":"delete","key":"<lowercase hex>"}`.
   The key is the hex string from the list, without a `hex:` prefix.
5. **Apply, one row at a time.** For each request file you run:

   ```bash
   bash ~/aorg-owner/cutover-blockers-apply.sh ~/aorg-owner/request.json
   ```

   The script checks the request with the installed helper's own parser first (a request the helper would refuse
   stops here, before anything is placed), clears leftovers of an interrupted earlier run, puts the request in your
   export directory (never replacing a different one that is already there), runs the helper, which runs `storage
   cutover-blockers fix` or `delete` (with `--confirm`) as the service user and deletes the request when the command
   succeeded, then moves what the command printed to
   `~/aorg-owner/blockers/<UTC stamp>/aorg-cutover-blockers-result-<stamp>.txt` and shows it. After a success it
   offers to delete your copy of the request file (it holds the value; `--delete-request` does it without asking).
   The helper accepts exactly one action per request and refuses unknown fields.

   Two ways it can stop, and what each means:
   - **`NOT RUN`.** The helper refused before it started anything (the service was not stopped, the request was
     not acceptable, the export directory was wrong). Nothing changed, and the script has already removed the
     request it placed. Fix the cause and run it again.
   - **`FAILED ... MAY have been applied`.** The helper started the command and it failed. The request stays and the
     change may or may not have happened: run the list script again before trying again.
6. **List again**, with the service still stopped (the list script refuses once it is running), until it prints
   "No blocking rows: the cutover preflight is clean." You delete no file by hand: the apply script offers to
   delete your copy of each request after a success (`--delete-request` does it without asking) and has already
   removed the one it placed after a `NOT RUN`. Leave the `.json` files from the list where they are until Step 4
   has succeeded (the Undo needs them, and they hold values); the agents tell you when they can go.
7. **Start the service again** before Step 1 (it needs the web app): `bash ~/aorg-owner/service-start.sh`
   (`make service-start` for the agents). It does nothing if the unit is already `active`, otherwise runs the granted
   `sudo -n /usr/bin/systemctl start <unit>` and waits until the unit is `active`: up to the unit's own
   `TimeoutStartUSec` plus 60 seconds (300 + 60 for this service, which is `Type=notify`, because the start itself
   blocks until the app says it is ready); a unit that ends `failed` ends the wait at once.

The agents' Mac-side equivalents are `make cutover-blockers-list` and `make cutover-blockers-apply REQUEST=<file>`;
they leave the same files in `~/aorg-offhost/<UTC stamp>/` and say the same things (including `NOT RUN`, after
which they remove the request they sent). The helpers run the command with the binary installed at the host's
`bin`; if that binary has no `storage cutover-blockers` command the helper prints the command's refusal and
delivers nothing (only a binary older than v0.232.0 would, [gap 2](#known-gaps)): stop and tell the agents. The production host does not need any of this:
it is on Path A.

**Check:** part 6's list (taken before part 7, while the service is stopped) printed "No blocking rows: the
cutover preflight is clean.", Step 2's dry run reports 0 blocking rows and no merge in progress, and the service is
`active` again (`bash ~/aorg-owner/service-start.sh` says so).

**Undo:** a `fix` can be put back by applying a `fix` of the old value, which the `.json` from the list before it still holds:
keep that file until Step 4 has succeeded. **A `delete` has no tracked undo before Step 4.** The only tracked way
back is the restore point from part 1: `make rollback-restore ROLLBACK_ARCHIVE=<that archive>` restores the data,
but it also installs `.prev`, and it refuses unless `.prev`'s storage levels equal the archive's, so it may not be
usable before Step 4 ([gap 5](#known-gaps)). That is why the agents confirm each `delete` with you before they write
its request, and why part 1 comes first.

### Step 1: archive, off host

**Do.** In the web app, signed in as the owner, open **Settings → Library** and press **Create Backup**. Wait for
the new file to appear in the list, then press that row's **Download** button (it fetches
`/api/core/v1/backups/<id>/download` as the signed-in owner) and keep the file off the host.

The archive alone cannot be restored without the install's key and config. Keep them with it:
`.encryption_key` and `<db parent>/config.yaml`. They are readable only by the service user, so copy them with the
helper, from your Mac:

```bash
make export-install-secrets
```

It leaves the files in `~/aorg-offhost/<UTC stamp>/` (mode 0700; override with `OFFHOST_DIR=<dir>`), checks their
size and sha256, and deletes the copies it made on the host. A `config.yaml` that does not exist is reported as
absent, which is normal. These files let whoever holds them decrypt the install's secrets: keep them with the
archive, off shared storage.

**Check:** the new archive is in the Library list with today's time, and your off-host copy has the same size.

**Undo:** nothing on the service changed. Delete the archive from the Library list if you do not want it.

### Step 2: dry run (mandatory)

**Do.** Run the R2 binary's dry run on a copy of the Step 1 archive. It needs linux/amd64, so run it on `<server>`
itself, as your own user, in a scratch directory you own:

```bash
ssh <server>
mkdir -p <scratch> && cd <scratch>
gh release download <RC tag> --repo falkcorp/audiobook-organizer --pattern 'audiobook-organizer_Linux_x86_64'
chmod +x audiobook-organizer_Linux_x86_64
./audiobook-organizer_Linux_x86_64 --version          # must print the RC version
cp <path to your copy of the Step 1 archive> ./<archive>
./audiobook-organizer_Linux_x86_64 storage migrate --dry-run --from-archive ./<archive>
```

It prints per-step counts, quarantined rows and durations. It reads the archive copy and writes nothing to the live
store.

**Check:**
- Path A: 0 pending steps and 0 quarantined rows (ruling O-1). Anything else: stop and look.
- Path B: no failure, no blocking identity row, no merge in progress, and every quarantined row explained. If not,
  go back to Step 0, then run the dry run again; or stop and write down why.

**Undo:** delete the scratch directory: `rm -rf <scratch>`. It holds a copy of production data, so do this when
you are done either way.

### Step 3: env names

**Do** (both paths). From your checkout, on `main`:

```bash
cp -p deploy/local.conf ~/local.conf.pre-r2 && chmod 600 ~/local.conf.pre-r2
make deploy-env-check
```

**Check:** it prints `deploy/local.conf sets no retired env name.` and `Makefile.local's deploy recipes go through
the install-staged helper.` If it names a retired name instead, rename it in `deploy/local.conf` to the successor
it names (the R2 release note's rename table lists them all) and run `make deploy-env-check` again. A retired name
that is still set refuses the new binary's boot, so never skip this check.

Path B only: the host's own unit drop-ins, compose `.env` or plist may also set old names. On this host class they
come only from `deploy/local.conf` and `host.conf`; `host.conf` holds no `Environment=` lines.

**Undo:** `cp -p ~/local.conf.pre-r2 deploy/local.conf`. Nothing reaches the host until Step 4.

### Step 4: deploy the RC

#### Path A: deploy through the pipeline

**Do.** After the owner's go, an agent merges the gate entry for the tree (an `infra-docs` PR adding the line to
`rehearsed-trees.txt`) and requests the deploy of `main`'s tip:

```bash
deploy/audiobook-organizer/request-deploy.sh
```

The pipeline builds `main`'s tip, refuses it unless the tree is listed (books goes from level 3 to 4 here), deploys
with `DEPLOY_READY_TIMEOUT=4200`, and rolls back by itself if the deploy fails. Write down the deployed commit:
Keep cuts the release from it.

**Check:** the pipeline's commit status in `infra-docs` is success, `curl -s <abo-url>/health` reports `ready`
true, and `ssh <server> systemctl show -p NRestarts audiobook-organizer.service` prints `NRestarts=0`. The first
boot writes `<library root>/.mediacore/root.json`; that file is expected. Then do the sign-in check and the
compaction below, exactly as Path B does.

#### Path B: deploy the RC

**Do.** Deploy the newest `v<X.Y.Z>-rc.<N>` prerelease that satisfies precondition P1. Write the tag down: Keep
cuts the release from it. Never deploy a local build or an untagged commit.

```bash
make deploy-release RELEASE=<RC tag> DEPLOY_READY_TIMEOUT=4200
```

`deploy-release` runs `deploy-env-check` first, has the current binary download the tag on `<server>`, checks the
downloaded file's own version, uploads `deploy/local.conf`, and installs the unit and binary through the helpers.
The binary it replaces is kept as `.prev`, with the unit and `local.conf` it ran under. 4200 seconds is the F3-07
figure; Path B's whole-cutover boot is unmeasured ([gap 3](#known-gaps)), so keep it.

While it waits, you can watch the boot: `ssh <server> journalctl -u audiobook-organizer -f`.

**Check:**
- The target ends with the deployed version matching the RC.
- `ssh <server> <DEPLOY_BIN> --version` (the binary path from `Makefile.local`) prints the RC tag's version
  `v<X.Y.Z>-rc.<N>`. Any other string means a different binary is running: stop and roll back.
- `curl -s <abo-url>/health` reports `ready` true.
- The boot was not restarted by systemd: `ssh <server> systemctl show -p NRestarts audiobook-organizer.service`
  prints `NRestarts=0`. A restart means the start timeout fired again: tell the agents (P1 and P2 should have
  caught it).

**Undo,** pick by what happened:
- The new binary refused the store before changing it (exit 78, or the version check failed before any migration
  ran): `make rollback`. It swaps `.prev` back with its own unit and `local.conf`, and it refuses by itself if a
  store level step already ran. **One exit 78 is the exception:** if the log says a cutover step's record does not
  decode (`journalctl -u audiobook-organizer -n 20`, and the deploy's own message says the same), nothing can tell
  whether that step ran. Do not restart, and do not run `make rollback` or `make rollback-restore`: neither has been
  tested against an unreadable record. Tell the agents, report the record, and keep the store as it is.
- A level step ran (Path B always; Path A only if R2 carries a new one): `make rollback-restore`. See
  [Roll back](#roll-back) for what that costs.

**First, still before anything stops the service: check that you can sign in.** The compaction below is started in
the web app as the owner, so find out now that you can. After the flip the owner signs in through Cloudflare
Access: open the web app and sign in.

**Check:** the owner is signed in. If so, go on to the compaction.

**If you cannot sign in, stop here and tell the agents.** Do not stop or restart the service to fix it. The fallback
is the offline `users reset-password` with the RC binary, but it runs only on a stopped store, and its first action
is a stop. Before the compaction that stop is exactly the uncompacted first stop that the compaction below exists to
avoid. No offline
command or owner script compacts the store (a search of `cmd/`, `core/app/`, `deploy/owner/` and the Makefile found
none); the compaction is a task started from the web app, so the owner cannot run it until the sign-in works.
The agents decide whether to take the risky stop and what to run (the same "tell the agents first" rule as the
rollback in the compaction's Undo below). They supply the reset-password script first (the tracked todo
`F4-08-OWNER-RESET`); you type nothing until they have.
Path B has no `users reset-password` at all on the pre-freeze binary; it exists only on the RC, once Step 4's boot
has run the migrations.

**Before anything stops the service: compact the store.** This is the last step of the cutover itself. A store the
cutover has just written in bulk is mostly compaction debt, and a stop waits for a compaction that is still running.
On a test store shaped like R2's (4.7 GB), the first stop after the bulk write took between 2.3 and 27.2 seconds,
against the 25 seconds the app allows for shutting down, and one stop ended with `kernel: logging close: context
deadline exceeded`. After one full compaction, stops took 2.3 to 2.9 seconds.

In the web app, signed in as the owner, open the task list and start **Compact the main store**
(`core.storage.compact`; the title is the task's own, `core/internal/storagetasks/kinds.go`). Wait until that run shows as finished. Until then, do not
stop, restart or redeploy the service.

**Check:** the compaction run finished without an error.

**Undo:** none needed. A compaction rewrites store files and changes no data. If you must stop the service before
it finishes (a rollback), tell the agents first: that stop is the one the shutdown budget may not cover.

### Step 5: webhook receivers

**Do** (Path B; Path A records the F7-09 deploy). Switch each webhook receiver to core's format: the
`X-Mediacore-Delivery` header and the timestamped `X-Mediacore-Signature`. The OIDC redirect URI does not change.

**Check:** smoke check 4 below (a webhook reaches its receiver).

**Undo:** switch the receiver back, and only after a rollback.

### Step 6: rules and dashboards

**Do** (Path B; Path A only if R2 changed them since F8-04a). Reload the Prometheus rules and Grafana dashboards R2
ships under `deploy/prometheus/` and `deploy/grafana/`. After F8-04a, `/metrics` needs an API key holding the
`core:metrics.read` scope, so check that the scrape key in your Prometheus config holds it.

**Check:** smoke check 5 below (the scrape answers and the alerts evaluate).

**Undo:** reload the previous release's files from the same directories at the previous tag.

### Step 7: keyring export

**Do** (both paths; not recorded as done on Path A). After the R2 boot, write the keyring to the off-host place
where you keep backups:

The keyring export reads the live install's secrets, so it runs as the service user; do not type it yourself
(`sudo -u` is what the helper replaces). The helper runs `audiobook-organizer secrets export-keyring --out <file>`
for you, mode 0600. From your Mac, with the service running:

```bash
make export-keyring
```

It runs the command through the rollback helper and brings the file to `~/aorg-offhost/<UTC stamp>/` (override
with `OFFHOST_DIR=<dir>`), checks its size and sha256 and deletes the host's copy. It needs the helper bundle
reinstalled with the export helpers, `export_dir` and the ABO offline environment (precondition P6).

**Check:** the target prints one line, `<local path>  <bytes> bytes  sha256 <hash>`, then `The remote copies are
deleted.`, and health stops warning `secrets_keyring_not_exported`. The warning alone proves nothing: the binary
records the export before the file is delivered, so it clears even when the copy fails.

**Undo:** nothing on the service changes. Delete the file if you wrote it to the wrong place.

### Step 8: re-send invites

**Do** (Path B; Path A records the F4-08 deploy). Every open invite link stops working at R2. Re-send each open
invite from the Users page.

**Check:** the invite list shows the new send time.

**Undo:** none needed. A re-sent invite replaces the old link.

## Smoke run

**Ruling O-4:** a one-hour checklist on the RC. Run a full-day soak only if the RC carries code the production host
never ran.

1. Sign in to the web app.
2. An ABS phone app keeps its session and syncs progress.
3. A library scan and a scheduled task each run once, with no catch-up storm.
4. A webhook reaches its receiver.
5. The Prometheus scrape answers and the alerts evaluate.
6. Health shows no quarantined row.

## Keep or roll back

### Keep

**Path A.** Cut the R2 production release from the deployed commit. If `main`'s tip is still that commit
(`git ls-remote https://github.com/falkcorp/audiobook-organizer refs/heads/main` prints it), dispatch on `main`:

```bash
gh workflow run release-prod.yml --repo falkcorp/audiobook-organizer --ref main -f release-type=auto
```

If `main` has moved on, do not dispatch on `main`: the release would include commits the smoke run never saw. Tell
the agents; they push a branch at the deployed commit and dispatch from it with `-f skip-changelog-collect=true`,
as Path B does from its tag. Then follow steps 1 to 4 below.

**Path B.** Cut the R2 production release from the RC tag you deployed, never from `main`:

```bash
gh workflow run release-prod.yml --ref <RC tag> -f skip-changelog-collect=true
```

`skip-changelog-collect` is needed because the changelog job only runs from `main` (ruling O-3, input added by
#4959). An agent PR on `main` folds the changelog fragments in afterwards.

Then, in order:
1. Write down the production tag the run creates. It names the same commit as the RC tag, and it is R3's upgrade
   floor (R3-02).
2. Prepend the R2 release note to the release's generated notes. Never replace them.
3. Take a new off-host archive (Step 1 again).
4. End the freeze:

```bash
gh variable set RELEASE_FREEZE --body ''
gh variable get RELEASE_FREEZE
```

**Check:** the second command prints an empty value. The release binaries are rebuilt at the RC's commit: the same
commit as what you smoked, not the same bytes.

**Undo:** before the freeze ends, delete the draft release and tag on GitHub if the run produced the wrong one, and
dispatch again.

**Ruling O-5:** the updater downloads goreleaser's raw asset name (`internal/updater.FetchOptions()`); F8-04b wires
it.

### Roll back

`make rollback-restore` stops the service, restores the pre-upgrade checkpoint with the current binary (as the
service user, through the restore-offline helper), puts `.prev` back with its own unit and `local.conf`, and starts
it. Its branches:

- **Checkpoint** (the default): `make rollback-restore`. The checkpoint is kept 7 days after it stops being needed;
  `storage prune-checkpoints` deletes it earlier.
- **Archive** (the checkpoint is gone): `make rollback-restore ROLLBACK_ARCHIVE=<archive>`, a file name inside the
  helpers' archive directory, not a path. It discards every write since that archive.
- **After a hotfix**: `make rollback-restore RELEASE=<tag>`, where the tag is the one in `ci/prefreeze_release.txt`
  at the R2 commit you deployed. That equals the checkpoint record's `from_release`, and it is the tag the recipe
  names when it refuses.
- It refuses while a swap is in flight. If a failed checkpoint boot left `<state dir>/restore/<id>/inflight.json`
  behind, stop and ask the agents: finishing that by hand means running the previous binary's
  `storage restore-offline --checkpoint <name>` as the service user, and no helper runs that form yet.

**Check:** `curl -s <abo-url>/health` reports `ready` true, and `--version` prints the previous release.

**Upgrading again after a rollback:** the restore applies the store and runs no hook; the first start of the
upgraded build after it runs the restore's hooks once, and everyone is signed out once (sessions end; keys revoked
since the upgrade stay revoked, and a key made while the previous build was running needs confirming, as does every key
if the journal cannot vouch for the interval; undoing a restore likewise asks to confirm the keys created between the archive and the restore that is undone). It needs no command of its own: tell the people who use the install before that start. The start after it
runs nothing. A `storage reset` between the two does not run them either: the first start after the reset does,
against the fresh store.

After a rollback or a restore, an account that signed in after the upgrade may have its password sign-in refused and be
asked for a password reset. Run the offline `users reset-password <name>` command for that account, with the service
stopped.

**What a restore costs:** every write since the upgrade (imports, edits, phone progress) is lost, and every
credential revoked, user disabled or password changed on R2 comes back. After a rollback, repeat those
revocations. This is why fixing forward is the default.

## Freeze hotfix

A production defect found between the start of the freeze and the R2 release is fixed by default in a release cut
from the pre-freeze release plus the fix, never from the R1 tag.

1. Branch from the tag in `ci/prefreeze_release.txt`, apply the fix, cut the production release from that branch,
   and deploy it as usual.
2. One agent PR on `main` replaces the tag line of `ci/prefreeze_release.txt` with the hotfix tag and re-runs the
   restore drill (`TestRollbackRestoreBootsPreviousBuild`) and `TestCutoverRefusedByOlderBuilds` against the hotfix
   binary.
3. The R2 build then embeds the hotfix tag as the checkpoint record's `from_release`, and that tag, not the
   original, is what `make rollback-restore RELEASE=` names.

On a host that already runs mid-R2 `main` (Path A, the production host), a defect is fixed forward on `main`
instead.

## Known gaps

Closed since the first draft: Keep from an RC tag (#4959, the `skip-changelog-collect` input) and a tracked target
that deploys a tagged RC (#4962, #4964, #4966: `make deploy-release`), and a tracked target for `host.conf`
(`make install-host-conf`: write `deploy/host.conf` from `deploy/host.conf.example`, run it as a dry run that checks
the file with the rollback helper's own rules and shows the diff, then `APPLY=1` on the deploy host; it installs
`root:root` `0644`, runs `daemon-reload` and never restarts the service). It is not needed for R2 on the current host.

Still open:

1. **Closed: the off-host copy of the archive.** F8-04a is live: the core backups page downloads an archive
   (`GET /api/core/v1/backups/{id}/download`, owner only, audited as `core.backup.download`).
2. **Closed: the pre-freeze binary has `storage cutover-blockers`.** `v0.232.0` contains `6ccfe93e6` and registers
   `cutoverBlockersCommand` at `core/app/offline.go:52`. The helpers run the command of the binary installed at the
   host's `bin`, so a host still on a binary older than `v0.232.0` would print the command's refusal and deliver
   nothing: stop and tell the agents. The production host is on Path A and does not need it.
3. **The measured R2 boot time.** Path A: READY in 37.5 s on the prod copy under load (rehearsal 1, 2026-12-13),
   so the pipeline's `DEPLOY_READY_TIMEOUT=4200` leaves ample margin and stays. Path B, the whole cutover in one
   boot, has no measurement on production-shaped data; keep 4200 there. The Docker `start_period` is not set for
   R2: the production host runs systemd.
4. **The state-directory variable is static in `rollback.conf`.** `ABO_CORE_PATHS_STATE_DIR` alone works with a
   pre-flip binary only because the production host's `state_dir` is the compiled default,
   `/var/lib/audiobook-organizer`. On a host with a different `state_dir`, a rollback to a pre-flip binary refuses
   (fail-closed: "core's state directory ... is not ABO's ..."); it does not open the wrong directory. The release
   fetch (`make rollback-restore RELEASE=<tag>`) already handles both generations: it retries once with
   `ABK_STATE_DIR` on exactly that refusal. What remains is the static name in `rollback.conf`; the general fix is a
   helper that picks the variable name by binary generation, scheduled after R2.

5. **An archive restore that keeps the current binary.** `make rollback-restore ROLLBACK_ARCHIVE=<archive>` also
   installs `.prev` and requires `.prev`'s storage levels to equal the archive's. Before Step 4 there is no R2
   checkpoint, so a Step 0 `delete` can only be undone that way, and it may be refused. A restore of an archive that
   leaves the binary alone is not built.
6. **The shutdown budget after a bulk write.** Step 4's compaction keeps the first stop inside the budget, and
   precondition P7 proves it on the prod copy. The product fix (the store's close gets its own budget, or a stop
   cancels a running compaction) is open as `STOP-BUDGET-AFTER-BULK-WRITE` in `TODO.md`.

## Record

One tracking-issue comment, with no hosts, paths, secrets or values:

```
OWNER-05 recorded <date>
path: A | B; preconditions P1-P7: held
step 0: no merge in progress (if one was, you stopped and told the agents), blocking rows <n> fixed/deleted (Path A: from the F4-08 deploy)
dry run: done (<n> pending, <n> quarantined, <n> blocking); env check: clean
deployed <RC tag | main commit (Path A)>, version string matched: yes; NRestarts=0: yes; signed in before the compaction: yes; compacted before the first stop: yes
webhooks switched <n>; keyring exported: yes; invites re-sent <n>; smoke run: done | skipped
decision: kept (R2 release <tag>, cut from <RC tag | deployed commit>; RELEASE_FREEZE cleared on <date>) | rolled back (<reason>)
```
