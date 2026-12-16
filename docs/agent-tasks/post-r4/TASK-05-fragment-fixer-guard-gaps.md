<!-- file: docs/agent-tasks/post-r4/TASK-05-fragment-fixer-guard-gaps.md -->
<!-- guid: 798f205d-cce3-4798-b9d8-ae11758b0d1b -->

# TASK-05: Close the merge-chapter repair's title-guard gaps and match retagged copies by audio

**Gate:** EXECUTE AUTONOMOUSLY for code and tests. Worktree, PR, admin-merge (see `docs/agent-tasks/HANDOFF.md` §4). Do not deploy, and never run a plan or an apply on prod: Claude does that with the owner.
**Priority:** P2 · **Effort:** M · **Recommended:** a careful Go implementer · **Depends on:** none (#5380 and #5405 are merged)

## ⛔ START HERE

```bash
git fetch origin
git worktree add ../audiobook-organizer-frag-guard -b agent/fragment-guard-gaps origin/main
cd ../audiobook-organizer-frag-guard
```

Read `CLAUDE.md` first. Do NOT run `go work init`. The maintenance test package compiles at about 11 GB peak, so run it with `go test -p 1`.

## Background

The Repairs fixer "Merge chapter files into their book" (`fragment-consolidation`, `internal/plugins/maintenance/fragment_consolidation_fixer.go`) folds chapter files that an old scan imported as their own books into the book they belong to. Three PRs on 2026-12-16 changed it:

- **#5380, version twins.** When every parent the fragment matches is in one version group, the primary is the single parent (`disregardVersionTwins`).
- **#5380, book-level hash fallback.** When the fragment's file row has no hash, the fixer tries the book's `file_hash` / `original_file_hash` / `organized_file_hash` (`fragEvBookHash`). That proves a copy, never a repoint.
- **#5405, title guard.** A fragment whose title names a work, and whose single parent's title shares no word with it, is held as `held_title_mismatch` (`fragment_title_guard.go`). The reason is that some parents are books assembled around another work's file, for example "2021" holding a Project Hail Mary file.

On prod (op 01M9ZZG6NM5BFJTK2YF628J0H8), the guard held 16 of 19 known wrong-parent rows. The owner applied the other 688 rows (op 01MA0099Z3AVQECXEV6E3X6JVB). Three gaps are left.

## Gap 1: junk-title fragments are exempt from the guard

`fragTitleMismatch` returns "" for chapter-only, placeholder (`IsUnsearchableTitle`) and boilerplate titles, because such a title names no work. But a junk-titled fragment can still be folded into a wrong parent. Prod example: a "read by narrator" fragment, the second file of a Jonathan Strange & Mr Norrell set, matched by hash into **Piranesi**.

**Fix direction:** when the fragment's title names no work, compare something that does:
- the fragment's folder name, or its import path's folder
- its album tag (`fragFile.Album`)
- its author against the parent's author (`lib.authorName`)

Hold the fragment when that evidence disagrees with the parent. When there is no evidence either way, leave it as today (applicable). Review the design adversarially first: count how many of today's applicable junk-title rows would flip. If you can't measure that from a fixture, say so in the PR.

## Gap 2: titles that share only subtitle or genre words pass the guard

"Throne of the Ancients (A LitRPG Adventure)" was matched to "Echoes of the System: A LitRPG Adventure". They share only "litrpg" and "adventure", so the guard did not fire.

**Fix direction:** compare the main title only. Strip a parenthesized or bracketed suffix and anything after ": " before tokenizing, on both sides. Also add genre and marketing words such as "litrpg", "gamelit", "novel", "series", "saga" and "adventure" to `fragTitleStopWords`. Keep "Anansi Boys" vs "AB-1_02 - Anansi Boys" passing. The existing `TestFragmentFixer_TitleGuard` table is the place for new cases.

## Gap 3: retagged copies (same audio, different bytes) match nothing

The Graveyard Book's organized chapter copies had the same audio as the full book's files. Their tags were rewritten, so whole-file hashes differ, and for those rows the book-level hash did not exist either. Content proof (`fragment_copy_content.go`) compares whole-file bytes, and the owner's earlier `skipped_retagged_copies` rule holds such rows.

**Fix direction (plan first, no code until the owner approves):** an audio-stream hash that hashes the decoded or demuxed audio packets and ignores the tags. Examples are an MD5 of `ffmpeg -map 0:a -c copy -f md5`, or reuse of an existing fingerprint (`internal/fingerprint`, window bands) if one already identifies identical audio. Write the plan in this task's PR as `docs/agent-tasks/post-r4/TASK-05-audio-hash-plan.md`. It should cover where the hash is computed and stored, its cost across about 65k files (bounded worker pool per CLAUDE.md), and how it becomes match evidence: copy only, never a repoint.

## Verify

- `go test -p 1 ./internal/plugins/maintenance/ -run 'Fragment|TitleGuard|BookHash|VersionTwin' -count=1`
- Then the whole package. `TestT6Kinds_EffectsUseOnlyOpsResources` fails on main as of 2026-12-16 (31 vs 32 Resource constants). Don't count it against your PR; fix it only if you are in that file anyway.
- Add a changelog fragment (headerless) under `changelog.d/`.

## Do not

- Run the fixer's plan or apply on prod, or touch prod data.
- Loosen any existing hold (`skipped_retagged_copies`, `held_ambiguous_parent`, the iTunes-parent identity gate) without the owner.
- Change the hash-copy exemption in the guard (owner rule 2026-10-21: hash-copy children are titled apart from their parent by design).
