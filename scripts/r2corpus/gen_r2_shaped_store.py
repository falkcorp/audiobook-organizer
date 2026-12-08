#!/usr/bin/env python3
# file: scripts/r2corpus/gen_r2_shaped_store.py
# version: 0.2.1
# guid: e8d41b7a-52c9-4f06-9a3e-1b70c6d2f485
# last-edited: 2026-12-07
"""Generate the R2-shaped production store: the frozen R2 fixture grown to P1 scale.

``internal/books/testdata/r2store`` is the store the R2 release leaves behind, frozen
as files. This script grows a copy of it to the owner's recorded P1 counts and sizes
(``internal/books/testdata/r2corpus/p1_counts.json``: keys, raw key bytes and raw
value bytes per key family), which the ``production-shaped-store-r2`` job boots the
current build on for the boot-time measurement. The R0-derived store the
``production-shaped-store`` job uses cannot be booted past the R3 upgrade floor
(R3 refuses R0 stores); this one can, so the job survives R3-02e-1. The store is
never committed: the job generates it each run.

The script:

1. checks the fixture against ``r2store.json``: every file and its sha256, and no
   file the manifest does not list. A mismatch exits non-zero, so a fixture the
   repository's ``.gitignore`` thinned out, or one edited by hand, is caught here;
2. copies the fixture into ``--out`` (``db/`` beside ``state/``, as serve lays it
   out);
3. builds and runs the Go row writer (``scripts/r2corpus/shapedr2``, build tag
   ``r2corpus_shaped_r2``), which clones the fixture's own entity groups (an
   activity entry with its index rows) until each family reaches its P1 count at
   ``--scale``, and its tasks stage, which grows core's ``c/tasks/`` keyspace to
   the P1 operation families: M4 imported every HEAD operation into core as a
   run, so the fixture holds runs and no ``opv2:``/``opv3:`` row, and the stage
   clones its terminal runs through core's own importer (``tasks_stage`` in the
   report). Identity is not among them: the R2 cutover moved it into core's
   ``c/auth/``, which the row writer never writes;
4. runs the identity stage, ``TestShapedR2Identity_Mint`` (internal/books): it
   boots the composition on the store and mints the API keys P1 holds beyond the
   fixture's through core's own ``AdminCreateAPIKey``, then prunes what the boots
   left (checkpoints, logs) down to the files the fixture keeps. Its boot is the
   upgrade boot, the store's first by the current build, where any migration
   the build has pending runs (none on today's fixture, whose M3 to M6 are
   topped-up done records): the stage records its time, its phase samples and
   what the gap-fill strip did (``gap_fill_strip``: run, or not exercised and
   why) in ``identity_stage.upgrade_boot`` (the boot-time test holds it to the
   limit, and the summary prints the strip's line),
   and fails if the boot rewrote, removed or added anything watched beyond its
   minted keys and the activity families it names;
5. writes ``<out>/store_manifest.json``, every file of the generated store except
   itself as ``{"path", "size", "sha256"}``, which the boot-time measurement checks
   before it boots;
6. writes ``--report``, a counts-only record: per family what P1 asked for and what
   the store holds, and, for each family the generator leaves as the fixture had it
   because no R2 writer ever wrote a row of it, its P1 key count and its share of
   the P1 bytes (what the shaped store lacks of production, in numbers).

The fixture's rows are never deleted, and nothing under ``c/`` (core's keyspace) is
written except the tasks stage's ``c/tasks/`` rows, which core's importer builds;
no sidecar file is written. ``--scale`` is for local runs and the job's fast cell;
the job's full run uses scale 1.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile

REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]
BOOKS_REL = "internal/books"
FIXTURE_DIR = REPO_ROOT / BOOKS_REL / "testdata" / "r2store"
FIXTURE_MANIFEST = REPO_ROOT / BOOKS_REL / "testdata" / "r2store.json"
DEFAULT_COUNTS = REPO_ROOT / BOOKS_REL / "testdata" / "r2corpus" / "p1_counts.json"
SHAPED_PKG = "./scripts/r2corpus/shapedr2"
SHAPED_TAG = "r2corpus_shaped_r2"
STORE_MANIFEST = "store_manifest.json"
PEBBLE_REL = "db/audiobooks.pebble"
# What the fixture keeps of a store that has been booted, relative to its root
# (internal/books/r2store_gen_test.go r2StoreKept): everything else a boot leaves
# holds this machine's paths or times and is not a store.
KEPT = (
    "db/audiobooks.pebble",
    "db/audiobooks.pebble.storage-format",
    "db/audiobooks.pebble.storage-levels",
    "db/config.yaml",
    "db/library.bleve",
    "db/library.bleve.mapping",
    "db/library.bleve.rebuilding",
    "state/.encryption_key",
    "state/secrets.keyring",
)
IDENTITY_TEST = "TestShapedR2Identity_Mint"


class GenerateError(RuntimeError):
    """A precondition the generator cannot continue past (exit 1)."""


def sha256_file(path: pathlib.Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def store_files(root: pathlib.Path, exclude: frozenset[str] = frozenset()) -> list[dict]:
    """Every regular file under root as {"path", "size", "sha256"}, by path."""
    out = []
    for dirpath, _dirs, files in os.walk(root):
        for name in files:
            path = pathlib.Path(dirpath) / name
            rel = path.relative_to(root).as_posix()
            if rel in exclude:
                continue
            out.append({"path": rel, "size": path.stat().st_size, "sha256": sha256_file(path)})
    return sorted(out, key=lambda f: f["path"])


def check_fixture(root: pathlib.Path, manifest: dict) -> list[str]:
    """Problems between the fixture directory and r2store.json: missing, extra, sha256."""
    if not root.is_dir():
        return [f"{root} is not a directory"]
    entries = manifest.get("files")
    if not isinstance(entries, list) or not entries:
        return ["r2store.json lists no files"]
    want = {e["path"]: e["sha256"] for e in entries}
    have = {f["path"]: f["sha256"] for f in store_files(root)}
    problems = []
    for path in sorted(want.keys() - have.keys()):
        problems.append(f"{path}: in the manifest but not on disk")
    for path in sorted(have.keys() - want.keys()):
        problems.append(f"{path}: on disk but not in the manifest")
    for path in sorted(want.keys() & have.keys()):
        if want[path] != have[path]:
            problems.append(f"{path}: sha256 differs from the manifest")
    return problems


def load_counts(path: pathlib.Path) -> list[dict]:
    """The families of a p1_counts.json, checked for shape (counts only)."""
    doc = json.loads(path.read_text(encoding="utf-8"))
    fams = doc.get("families")
    if not isinstance(fams, list) or not fams:
        raise GenerateError(f"{path}: no families")
    seen = set()
    for f in fams:
        if not isinstance(f, dict) or set(f) != {
            "prefix",
            "keys",
            "raw_key_bytes",
            "raw_value_bytes",
        }:
            raise GenerateError(
                f"{path}: a family row is not {{prefix, keys, raw_key_bytes, raw_value_bytes}}: {f!r}"
            )
        if not f["prefix"] or f["prefix"] in seen:
            raise GenerateError(f"{path}: empty or repeated prefix {f['prefix']!r}")
        seen.add(f["prefix"])
        if any(
            not isinstance(f[k], int) or f[k] < 0
            for k in ("keys", "raw_key_bytes", "raw_value_bytes")
        ):
            raise GenerateError(
                f"{path}: {f['prefix']} has a count that is not a non-negative integer"
            )
    return fams


def skipped_summary(report: dict) -> list[dict]:
    """The families the generator leaves as the fixture had them because no R2
    writer wrote a row of them: P1 key count, P1 bytes and their share of all P1
    bytes. Counts only."""
    fams = report["families"]
    total = sum(f["p1_raw_key_bytes"] + f["p1_raw_value_bytes"] for f in fams)
    out = []
    for f in fams:
        if f["disposition"] != "absent":
            continue
        raw = f["p1_raw_key_bytes"] + f["p1_raw_value_bytes"]
        out.append(
            {
                "prefix": f["prefix"],
                "p1_keys": f["p1_keys"],
                "p1_raw_key_bytes": f["p1_raw_key_bytes"],
                "p1_raw_value_bytes": f["p1_raw_value_bytes"],
                "p1_byte_share": round(raw / total, 6) if total else 0.0,
                "keys_in_store": f["keys"],
                "reason": f["reason"],
            }
        )
    return out


def prune_to_kept(root: pathlib.Path) -> list[str]:
    """Delete every file under db/ and state/ that is not (under) a KEPT path;
    returns what it removed. A boot leaves checkpoints, logs and journals there."""
    removed = []
    for top in ("db", "state"):
        base = root / top
        if not base.is_dir():
            continue
        for path in sorted(base.iterdir()):
            rel = path.relative_to(root).as_posix()
            if rel in KEPT:
                continue
            removed.append(rel)
            if path.is_dir() and not path.is_symlink():
                shutil.rmtree(path)
            else:
                path.unlink()
    return removed


def run_identity_stage(go: str, store: pathlib.Path, scale: float, out_json: pathlib.Path) -> dict:
    """Run TestShapedR2Identity_Mint over the store in place and return its counts.
    The test must print its own PASS line: a skipped or renamed test exits 0."""
    env = dict(os.environ)
    env["R2STORE_SHAPED_IDENTITY_STORE"] = str(store)
    env["R2STORE_SHAPED_IDENTITY_SCALE"] = repr(float(scale))
    env["R2STORE_SHAPED_IDENTITY_OUT"] = str(out_json)
    cmd = [
        go,
        "test",
        f"./{BOOKS_REL}/",
        "-run",
        f"^{IDENTITY_TEST}$",
        "-count=1",
        "-v",
        "-timeout",
        "20m",
    ]
    proc = subprocess.run(
        cmd, cwd=REPO_ROOT, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True
    )
    if proc.returncode != 0:
        raise GenerateError(f"the identity stage exited {proc.returncode}:\n{proc.stdout[-4000:]}")
    if f"--- PASS: {IDENTITY_TEST} " not in proc.stdout:
        raise GenerateError(
            f"the identity stage did not run and pass (skipped, renamed or removed?):\n{proc.stdout[-2000:]}"
        )
    return json.loads(out_json.read_text(encoding="utf-8"))


# What the identity stage's boot may add to the grown families: it builds the
# composition (never runs it), which writes a few activity entries of its own.
STAGE_MAY_ADD = ("act:",)
STAGE_MAX_ADDED = 100
# The c/tasks/ families the identity stage's boot may add to. It builds the
# composition, never runs it, so no run starts; the kernel stores the definition
# snapshot of each kind the build registers that the fixture's did not
# (core/kernel/tasks.go upsertDefinitions).
TASKS_STAGE_MAY_ADD = ("c/tasks/def",)


def fold_stage_counts(report: dict, scan: dict) -> list[str]:
    """After the identity stage, set every family's key count to what a scan of the
    store holds (the scale invariants compare against the store as it stands when
    the boot test copies it), record what the stage added in `stage_added_keys`,
    and recompute `deviation` (target less keys) from the folded count: the row
    writer's figure predates the stage, so an activity entry the stage's boot
    wrote would otherwise leave a family one over its target with deviation 0.
    Returns the problems: a family that lost keys, or gained more than the stage may
    add (a few activity entries)."""
    by_prefix = {f["prefix"]: f for f in scan["families"]}
    problems = []
    for fam in report["families"]:
        now = by_prefix[fam["prefix"]]["keys"]
        delta = now - fam["keys"]
        fam["keys_generated"] = fam["keys"]
        fam["stage_added_keys"] = delta
        fam["keys"] = now
        if "target_keys" in fam:
            fam["deviation"] = fam["target_keys"] - now
        if delta < 0:
            problems.append(f"{fam['prefix']} lost {-delta} keys in the identity stage")
        elif delta and not (fam["prefix"].startswith(STAGE_MAY_ADD) and delta <= STAGE_MAX_ADDED):
            problems.append(f"{fam['prefix']} gained {delta} keys in the identity stage")
    # core's c/tasks/ families, the tasks stage's report, the same way.
    tasks = report["tasks_stage"]
    by_family = {f["prefix"]: f for f in scan["tasks"]}
    known = {f["family"] for f in tasks["families"]}
    for name in sorted(by_family.keys() - known):
        tasks["families"].append(
            {"family": name, "fixture_keys": 0, "generated_keys": 0, "keys": 0}
        )
    for fam in tasks["families"]:
        now = by_family.get(fam["family"], {}).get("keys", 0)
        delta = now - fam["keys"]
        fam["keys_generated"] = fam["keys"]
        fam["stage_added_keys"] = delta
        fam["keys"] = now
        if fam.get("p1"):
            fam["deviation"] = fam["target_keys"] - now
        if delta < 0:
            problems.append(f"{fam['family']} lost {-delta} keys in the identity stage")
        elif delta and not (
            fam["family"].startswith(TASKS_STAGE_MAY_ADD) and delta <= STAGE_MAX_ADDED
        ):
            problems.append(f"{fam['family']} gained {delta} keys in the identity stage")
    return problems


def record_invalid_json(report: dict, fixture_scan: dict, store_scan: dict) -> list[str]:
    """Record in `invalid_json` the torn values (open like JSON, do not parse) a
    scan finds per family in the fixture copy before the row writer and in the
    store after the identity stage, with both totals. Returns the problems: a
    family holding more torn values than the fixture did. The fixture plants a
    torn row on purpose; a store with more has cloned one, which P1 never held."""
    before = {
        f["prefix"]: f.get("invalid_json", 0)
        for f in fixture_scan["families"] + fixture_scan["tasks"]
    }
    fams, problems = [], []
    for f in store_scan["families"] + store_scan["tasks"]:
        now, was = f.get("invalid_json", 0), before.get(f["prefix"], 0)
        if now or was:
            fams.append({"prefix": f["prefix"], "fixture": was, "store": now})
        if now > was:
            problems.append(f"{f['prefix']} holds {now} torn values, the fixture {was}")
    report["invalid_json"] = {
        "fixture": sum(before.values()),
        "store": sum(
            f.get("invalid_json", 0) for f in store_scan["families"] + store_scan["tasks"]
        ),
        "families": fams,
    }
    return problems


def scan_store(exe: pathlib.Path, pebble_dir: pathlib.Path, out_json: pathlib.Path) -> dict:
    proc = subprocess.run(
        [str(exe), "-mode", "scan", "-store", str(pebble_dir), "-report", str(out_json)],
        cwd=REPO_ROOT,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        text=True,
    )
    if proc.returncode != 0:
        raise GenerateError(
            f"the row writer's scan exited {proc.returncode}:\n{proc.stderr[-4000:]}"
        )
    return json.loads(out_json.read_text(encoding="utf-8"))


def build_row_writer(go: str, dest: pathlib.Path) -> pathlib.Path:
    exe = dest / "shapedr2"
    subprocess.run(
        [go, "build", "-tags", SHAPED_TAG, "-o", str(exe), SHAPED_PKG], cwd=REPO_ROOT, check=True
    )
    return exe


def strip_line(ident: dict) -> str:
    """The summary line for what the gap-fill strip did in the upgrade boot. A
    strip that did not run is said in so many words, with what the store lacks;
    a stage report without the record is refused."""
    strip = (ident.get("upgrade_boot") or {}).get("gap_fill_strip")
    if not strip:
        raise GenerateError(
            "the identity stage recorded nothing about the gap-fill strip (identity_stage.upgrade_boot.gap_fill_strip)"
        )
    if strip.get("exercised"):
        return f"gap-fill strip: {strip['result']}"
    return f"gap-fill strip: strip not exercised in the upgrade boot ({strip['result']}); the store lacks {strip['fixture_lacks']}"


def print_report(report: dict, skipped: list[dict], out=None) -> None:
    out = out or sys.stdout
    fams = report["families"]
    print(f"R2-shaped store at scale {report['scale']}: {len(fams)} families", file=out)
    print(
        f"{'family':40} {'disposition':>11} {'target':>12} {'fixture':>8} {'generated':>12} {'keys':>12}",
        file=out,
    )
    for f in fams:
        print(
            f"{f['prefix']:40} {f['disposition']:>11} {f['target_keys']:>12} {f['fixture_keys']:>8} "
            f"{f['generated_keys']:>12} {f['keys']:>12}",
            file=out,
        )
        for note in f.get("notes") or []:
            print(f"{'':40}   note: {note}", file=out)
    tasks = report["tasks_stage"]
    print(
        f"tasks stage (core's c/tasks/): {tasks['templates']} template runs, "
        f"{tasks['skipped_templates']} skipped as torn",
        file=out,
    )
    print(
        f"{'family':40} {'p1':>24} {'target':>12} {'fixture':>8} {'generated':>12} {'keys':>12}",
        file=out,
    )
    for f in tasks["families"]:
        p1 = "+".join(f.get("p1") or []) or "follows runs"
        print(
            f"{f['family']:40} {p1:>24} {f.get('target_keys', 0):>12} {f['fixture_keys']:>8} "
            f"{f['generated_keys']:>12} {f['keys']:>12}",
            file=out,
        )
    ident = report["identity_stage"]
    print(
        f"identity (core's c/auth/): apikey: P1 {ident['p1_keys']}, target {ident['target_keys']}, "
        f"fixture {ident['fixture_keys']}, minted {ident['minted_keys']} ({ident['minted_revoked']} revoked), "
        f"now {ident['keys']} over {ident['owners']} owners",
        file=out,
    )
    print(strip_line(ident), file=out)
    print(f"skipped families ({len(skipped)}):", file=out)
    for s in skipped:
        print(
            f"  {s['prefix']:40} p1 keys {s['p1_keys']:>8}  p1 byte share {s['p1_byte_share']:.6f}",
            file=out,
        )
    print(f"fixture keys outside every family, left as they were: {report['other_keys']}", file=out)


def generate(args: argparse.Namespace) -> tuple[dict, list[dict]]:
    counts = pathlib.Path(args.counts)
    load_counts(counts)
    fixture = pathlib.Path(args.fixture)
    manifest = json.loads(pathlib.Path(args.fixture_manifest).read_text(encoding="utf-8"))
    out = pathlib.Path(args.out)
    if out.exists() and any(out.iterdir()):
        raise GenerateError(f"--out {out} exists and is not empty")

    problems = check_fixture(fixture, manifest)
    if problems:
        shown = "\n  ".join(problems[:20])
        more = f"\n  ... and {len(problems) - 20} more" if len(problems) > 20 else ""
        raise GenerateError(
            f"the R2 fixture {fixture} does not match {args.fixture_manifest}:\n  {shown}{more}"
        )

    out.mkdir(parents=True, exist_ok=True)
    shutil.copytree(fixture, out, dirs_exist_ok=True)
    for path in out.rglob("*"):  # the Go program writes into the copy
        path.chmod(path.stat().st_mode | 0o200)

    with tempfile.TemporaryDirectory(prefix="shapedr2-") as tmp:
        tmp_dir = pathlib.Path(tmp)
        exe = build_row_writer(args.go, tmp_dir)
        fixture_scan = scan_store(exe, out / PEBBLE_REL, tmp_dir / "fixture_scan.json")
        cmd = [
            str(exe),
            "-mode",
            "generate",
            "-store",
            str(out / PEBBLE_REL),
            "-counts",
            str(counts),
            "-scale",
            repr(float(args.scale)),
            "-report",
            str(tmp_dir / "report.json"),
        ]
        if args.workers:
            cmd += ["-workers", str(args.workers)]
        if args.no_settle:
            cmd += ["-settle=false"]
        # Its stdout is the report (read from the file); its stderr is Pebble's
        # recovery log, shown only when it fails.
        proc = subprocess.run(
            cmd, cwd=REPO_ROOT, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True
        )
        if proc.returncode != 0:
            raise GenerateError(f"the row writer exited {proc.returncode}:\n{proc.stderr[-4000:]}")
        report = json.loads((tmp_dir / "report.json").read_text(encoding="utf-8"))
        report["identity_stage"] = run_identity_stage(
            args.go, out, args.scale, tmp_dir / "identity.json"
        )
        store_scan = scan_store(exe, out / PEBBLE_REL, tmp_dir / "scan.json")
        problems = fold_stage_counts(report, store_scan)
        if problems:
            raise GenerateError(
                "the identity stage changed the grown families:\n  " + "\n  ".join(problems)
            )
        problems = record_invalid_json(report, fixture_scan, store_scan)
        if problems:
            raise GenerateError(
                "the generated store holds torn values the fixture did not:\n  "
                + "\n  ".join(problems)
            )

    report["pruned_after_boot"] = prune_to_kept(out)
    entries = store_files(out, exclude=frozenset({STORE_MANIFEST}))
    (out / STORE_MANIFEST).write_text(json.dumps(entries, indent=2) + "\n", encoding="utf-8")
    skipped = skipped_summary(report)
    if args.report:
        doc = dict(report)
        doc["skipped_families"] = skipped
        pathlib.Path(args.report).write_text(json.dumps(doc, indent=2) + "\n", encoding="utf-8")
    return report, skipped


def main(argv: list[str] | None = None) -> int:
    p = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    p.add_argument("--counts", default=str(DEFAULT_COUNTS), help="p1_counts.json")
    p.add_argument("--out", required=True, help="directory to write the store to (empty or absent)")
    p.add_argument(
        "--scale",
        type=float,
        default=1.0,
        help="fraction of the P1 counts (the job's fast cell uses 0.1)",
    )
    p.add_argument("--fixture", default=str(FIXTURE_DIR), help="the frozen R2 store")
    p.add_argument(
        "--fixture-manifest",
        default=str(FIXTURE_MANIFEST),
        help="r2store.json, the fixture's file list",
    )
    p.add_argument("--report", help="also write the generator's counts-only JSON report here")
    p.add_argument(
        "--workers", type=int, default=0, help="concurrent batch writers (default: one per CPU)"
    )
    p.add_argument(
        "--no-settle",
        action="store_true",
        help="skip the row writer's final full-range compaction: the store keeps the bulk load's compaction debt (reproduces the stop-time finding in the PR; never used by the job)",
    )
    p.add_argument("--go", default=os.environ.get("GO", "go"), help="the go command")
    args = p.parse_args(argv)
    if args.scale <= 0:
        p.error("--scale must be positive")
    try:
        report, skipped = generate(args)
    except GenerateError as e:
        print(f"gen_r2_shaped_store: {e}", file=sys.stderr)
        return 1
    except subprocess.CalledProcessError as e:
        print(
            f"gen_r2_shaped_store: {' '.join(map(str, e.cmd))} exited {e.returncode}",
            file=sys.stderr,
        )
        return 1
    print_report(report, skipped)
    return 0


if __name__ == "__main__":
    sys.exit(main())
