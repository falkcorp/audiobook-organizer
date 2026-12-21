<!-- file: docs/agent-tasks/contributor-dupes/TASK-02-author-dupe-list-quality.md -->
<!-- guid: 2bc7c7c1-2034-4109-ac91-6c534455224f -->

# TASK-02: a clean author dupes list

**Model:** Sonnet · **Priority:** P1 · **Effort:** S · **Topic:** `author-dupe-quality`

Read [README.md](README.md) first.

## Why

The first real prod scan (2026-12-21, op 01MACVWER8VWW7843GVY6NACMB) found 2,648 groups.
The right people are grouped (Brandon Sanderson with "Sanderson, Brandon" and
"+Brandon Sanderson"), but the list is noisy and has misses:

- Combined and junk records are grouped as if they were people: "Christopher Hopper,
  J. N. Chaney" twice, "Foodstuffs LitRPG Box Set_ Books 1-3" vs "... (Unabridged)",
  "Brandon Sanderson (GraphicAudio)" inside Sanderson's group.
- "JN Chaney" is not in the J. N. Chaney group; plain "Éric Vall" is not paired with
  "Eric Vall".

## Build (`internal/dedup/author.go`, `internal/personname`)

1. Classify each record before grouping with the combined-author fixer's own
   classifier (the one that yields `names_a_title`, `contributor_role`, split). Records
   that are combined, role-tagged or title junk don't join a person group; return them in
   a separate `needs_split` list on the result (the page shows them under "Fix these
   names first" with a link to Review → Repairs → combined author credits).
2. Fold diacritics (NFD + strip marks) and run-together initials ("JN" == "J. N.") in the
   normalized key. Keep the Jaro-Winkler pass as is.
3. Canonical pick: never prefer a name with a leading "+", "zz", "-" or a parenthetical.

## Tests

Table tests for each example above. Re-run the scan on prod after deploy and report the
new group count and `needs_split` count.
