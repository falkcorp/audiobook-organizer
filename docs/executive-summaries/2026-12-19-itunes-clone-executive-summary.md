<!-- file: docs/executive-summaries/2026-12-19-itunes-clone-executive-summary.md -->
<!-- guid: 58ccafb7-8a38-4735-8c36-37521bd53491 -->

# Recovering books stored only in iTunes

[Removal plan](../plans/2026-12-remove-itunes.md) · [Recovery task](../agent-tasks/remove-itunes/TASK-01b-clone-remaining-itunes-only-books.md)

## Executive summary

- The preview now finds books that have never been organized or grouped.
- It checks which audio files exist on disk, including those marked missing.
- It counts absent parts and leaves their records on the original book.
- It reuses an existing file only after comparing the full contents.
- It gives different files separate names. Undo preserves pre-existing files.

A production preview and a fresh count after recovery are still required before removing the iTunes protections.

## Finding the remaining books

**What it was** — The first recovery pass required a grouped, organized book. A missing part could also exclude an entire book.

**Why it mattered** — Around 1,136 books still depended on the iTunes folder after that pass.

**The fix** — The preview checks the files for each book and selects the best available version. Recovery adds the available parts to the library and leaves the iTunes files in place.

## Keeping existing files safe

**What it was** — Recovery stopped when the proposed name was already taken.

**Why it mattered** — Two files with the same name and size can contain different recordings. Removing a reused file during undo could also destroy an earlier copy.

**The fix** — Recovery compares the entire recording before reusing it and records which files it created. Different recordings get numbered names beside the original.
