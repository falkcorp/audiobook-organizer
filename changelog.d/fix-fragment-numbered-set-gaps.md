Fixed three wrong refusals in the `fragment-consolidation` planner, measured on prod plan `01M8ZJFFGMRBVJZ7J9GQ1AFDVX`.

- **Placeholder titles.** A numbered chapter set whose members are titled with a system placeholder ("read by narrator", "Unknown Title") is no longer held as "a work with a title of its own". This held 15 rows.
- **Disc folders.** Folders named apart only by a number are now held whole as the discs of one work. The number can lead (`01_<name>`, `02_<name>`) or close the name (`<name> Part 2`, `<name> 3`). A volume word (`Book 2`, `Vol. 2`) still marks separate works. The hold covers a disc whose files all share one name, and the last disc of a work whose other discs are already one book. Without this, the title fix would have assembled one book per disc for a 14-disc work.
- **Junk authors.** Chapter sets are no longer held as "two different authors" when the author fields are junk. That means a non-person name copied from the file's own title or folder ("chap-01"), or one name written with a stray separator ("- Jane Author"). Names are compared by their letters, digits and combining marks, so two names that differ only by a vowel sign stay two names. A name with no letters is never taken for another. Two real authors still hold the set.

`docs/plans/2026-12-03-fragment-planner-gaps.md` has the per-reason verdicts. They show that most chapter-split books are held by other causes, not by these rules:

- per-chapter version groups (owner decision D1)
- ambiguous duplicate or megarow parents
- missing or misrecorded file data

The same document gives the options for each of these.
