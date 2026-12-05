<!-- file: docs/plans/2026-12-03-fragment-planner-gaps.md -->
<!-- version: 1.0.0 -->
<!-- guid: b9c94d8b-dd89-4d88-b5ed-bd855557d05f -->
<!-- last-edited: 2026-12-04 -->

# Fragment-consolidation planner: why chapter-split books stay unplanned

Measured on prod plan op `01M8ZJFFGMRBVJZ7J9GQ1AFDVX` (`repairs.plan`,
`fragment-consolidation` lane, 2026-12-04 03:45 UTC). All 14,249 rows were
read through the API, GET only, and each top hold reason was sampled (10 to
17 rows each). No real titles or paths appear in this document.

The plan has 14,249 rows, and 55 of them are applicable. The chapter-set
classes (`parent-chapter-set`, `folder-chapter-set`, `no-parent`,
`parent-set-join-existing`) have 476 rows, and 1 of those is applicable.

## Short answer

`numberedSets` and the folder-set rules are **not** the main blocker. Most
of their refusals are correct. The chapter-split population is held by
four other things:

1. **Per-chapter version groups (owner decision D1).**
   - 2,682 of the 4,940 `lone_chapter` rows sit under the organizer's library
     root in one-chapter-per-folder copies.
   - All 11 `no_survivor` rows (546 books) are the source side of such groups.
     Every member in them is unorganized and non-primary.
2. **Ambiguous parents.** 4,009 fragments match two or more parent books.
   Those parents are duplicate copies of one another or author megarows, so
   `duplicate-copies` and `folder-books` have to run first.
3. **Files that are gone or misrecorded.**
   - 1,338 rows (4,785 books) have files missing on disk.
   - 74 chapter-set rows (975 books) recorded every member's original name as
     the same bare number.
   - 16 rows hold an import path with a second absolute path glued inside it.
4. **Separate works that only look like a series of chapters.** Most of the
   author-folder and same-number holds are iTunes author folders: each file is
   a whole book named "01 <Title>". These refusals are correct.

The planner's own wrong refusals add up to 3 shapes in 20 rows. This PR fixes
them (below). The expected movement is **+1 to +5 applicable rows**. The
exact figure needs a new plan run, because the existing-book, co-owner,
same-audio and version-group post-passes cannot be replayed from stored rows.

## Verdict per hold reason

| Hold (class) | Rows | Books | Sampled | Verdict | Notes |
|---|---:|---:|---:|---|---|
| `numbered_set_unsure`: folder named for the files' author | 139 | 936 | 10 | correct refusal | Every sample is a library author folder of whole books ("01 <Title>", where 01 is the track number). |
| `numbered_set_unsure`: two files carry the same chapter number | 58 | 331 | 10 + all 12 rows of 8 or more books | correct refusal | Each row holds several works that all start at 01. Exception: 1 time-range split (G6). |
| `numbered_set_unsure`: "titled X, not after its file" | 15 | 341 | 15 (all) | **planner gap** | Every row is held on the literal title "read by narrator", the old organizer's placeholder. **Fixed (F1).** 14 of the 15 are disc folders of one work (F2, G3). |
| `numbered_set_unsure`: different series / different authors / numbers not from 1 / disc-track across discs / ASIN / library root | 23 | 147 | 15 | correct refusal | Separate books, or partial sets with large gaps. |
| `numbered_set_unsure`: only N files (`fragNumberedMin = 8`) | **0** | 0 | n/a | not binding | No row in the plan carries this reason. `problem` is checked before `small`, and every 3-7 file set failed an earlier test. Lowering the minimum gains 0 rows and drops the guard against shelves of short works. **No change** (G8). |
| `files_missing` (all classes) | 1,338 | 4,785 | 10 + one file read | correct refusal | 1,286 rows are single `held` fragments. The chapter-set rows show 0 known durations, and the file read showed `file_exists: false`. The files are gone (G5). |
| `duration_gate` | 59 | 257 | 12 + all shapes | correct refusal | In 54 rows every file runs 120 min or more, so these are whole books. 1 row is counted "N of M" parts where M equals the file count (G7). |
| `duplicate_audio` | 14 | 675 | 3 | correct refusal | Other live books already hold the audio, or the files match rows of a book whose files are missing. These depend on dedup. |
| `track_order` | 17 | 254 | 17 (all) | correct refusal, data defect | 12 rows have every member's original name recorded as the same bare number ("25.mp3", which equals the track count). Several of them also carry a concatenated import path. The rest are real position clashes (G4). |
| `mixed_authors` (folder sets) | 5 | 132 | 5 (all) | **planner gap, 4 of 5** | The flagged "authors" were junk. In three rows the author field held the file's own name ("chap-01" against "chap-02"; a real author against "chap-11"; a catalogue code against another). Checked on every member: once those are set aside, each of the three has one author or none left. One row had a punctuation variant of a single name ("- Jane Author" against "Jane Author"). The 5th row is a junk title against "not specified" and stays held. **Fixed (F3).** |
| `chapter_gaps`, `no_title_key` | 8 | 225 | 7 | correct refusal | Partial sets, and folders that name no work. |
| `no_survivor` | 11 | 546 | 11 (all, flags read) | correct refusal, needs D1 | Every member is unorganized and non-primary: these are the source side of per-chapter version groups (G1). |
| `existing_book` (incl. all 52 `parent-set-join-existing` holds) | 182 | 3,013 | 5 + pattern table | correct refusal | Several same-titled books exist, totals disagree, or the authors differ. Depends on dedup. |
| `lone_chapter` | 4,940 | 4,940 | 20 + a folder census | mostly correct refusal; D1 for about 1,180 | 3,883 sit alone in their folder. 2,682 are under the library root. 1,179 share a chapter key across 3 or more folders (the per-chapter-folder shape, G1). The rest are whole single-file books ("01 <Title>"). |
| `skipped_ambiguous` | 4,009 | 14,287 (incl. parents) | 8 + a parent-shape census | correct refusal, ordering | 1,676 have same-size duplicate parents. 947 have one parent plus an author megarow (500 or more files). 1,152 have parents of different sizes. 77 have only megarows (G2). |

## What this PR changes

### F1: a placeholder title is no title of its own

`numberedSets` held a set when any member was "titled X, not after its file".
For the 15 prod rows that hold, X was always "read by narrator": the old
organizer pattern's placeholder, read back as the title of each renamed copy.
The test now also accepts `authorname.IsPlaceholderTitle`. That is the same
predicate the organizer and dedup use for "names no work". It also
counts an empty title as no title, so a member with no title no longer holds
the set. No prod row was held on an empty title.

A member with a real title of its own ("The Long Halloween" in a folder of
numbered chapters) still holds the set.

### F2: disc folders named apart only by a number are held whole

`01_dark_victory/`, `02_dark_victory/`, and so on: one work ripped one folder
per disc. `metadata.DiscFolder` reads only disc markers ("CD1", "Disc 2"), so
each of these folders was judged alone. Each passed every test once F1 lifted
the title hold.

Without F2, F1 would have made 14 rows of one 14-disc work each assemble a
book of one disc, titled after its disc folder.

`numberedDiscSiblings` finds folders under one parent whose names match once
the number is set aside, and holds them whole (`numbered_set_unsure`). It
reads:

- **Both number positions.** A leading number (`01_<name>`) or a closing
  one, with or without a part word (`<name> Part 2`, `<name> 3`). A name
  that ends in a volume word (`<series> Book 2`, `Vol. 2`) is separate
  works and is not read as a disc. Neither is a year (`<name> 1989`).
- **Every folder the library knows.** It reads the candidates' import
  folders and also every file row of the snapshot. So the last disc is still
  held when its sibling discs were already assembled into a multi-file book.
- **Every row shape.** It holds the numbered set, and also the key-group
  row a disc forms when all its files share one name (`Dark Victory 01` to
  `Dark Victory 08`).

The rule only adds holds, so a false match costs a row and never makes a
wrong merge. On the prod plan the leading form matches the 14 rows above.
Among the 5,311 folders the stored rows name in their reasons, the closing
form matches only `lone_chapter` folders, so it holds no row that is
applicable today. The fresh plan run (below) shows the full count.

### F3: junk author fields do not make two authors

- **`realAuthorID`.**
  - A non-person-shaped author that equals the book's own title is now
    treated as missing ("chap-01" by "chap-01"). The rule was already
    applied to an author equal to the folder name.
  - It reads the member's own import folder, and the work folder above it
    when that folder is a disc folder. Every caller now passes that folder.
    `groupAuthor` used to pass the row's folder, which for a parent set is
    the folder above the members.
  - A person-shaped name stays an author even when the title repeats it.
- **`fragMixedAuthors`** (the folder and parent sets) now uses `realAuthorID`,
  as `numberedSets` already did.
- **`fragAuthorsDiffer`** treats two names as one when `fragNameKey` gives
  both the same non-empty key ("- Jane Author" is Jane Author).
  - `fragNameKey` keeps letters, digits and combining marks. Marks carry
    the vowels of scripts such as Devanagari and Thai, so names that differ
    only by a vowel sign stay two names.
  - A name with no letters at all ("-", "?") is never the same name as
    another.
- **`numberedSets`** compares its members' authors by the same name key, not
  by author row, so two rows of one name do not hold a set. Checked on all 8
  numbered-set "different authors" rows: none has two rows of one name.

Two real authors still hold the set.

### Expected movement on the next plan

| Fix | Rows released from their current hold | Expected applicable | Why not more |
|---|---:|---:|---|
| F1 + F2 | 15 | +0 to +1 | 14 rows move to the F2 disc hold. They also had no survivor, because their primaries are the renamed copies and not the kept members (G3). The 1 remaining row has a survivor and no long files. It may still meet the same-audio hold against its source-side twin, which sits in a `no_survivor` row of the same work. |
| F3 | 4 | +0 to +4 | All 4 rows are organized, primary, under 120 min and have a survivor. Each next meets the folder-set join, version-group and duplicate-audio holds, which rows cannot replay. **1 of the 4 has members whose version groups hold download-folder sources (the D1 shape). It must be held or left out of any apply until D1 is decided**: applying it lets the hand-off promote those sources. |

### Before any apply

- Run a fresh `fragment-consolidation` plan on the deployed build. Diff it
  against `01M8ZJFFGMRBVJZ7J9GQ1AFDVX` row by row, and review every row whose
  state changed, before applying anything.
- Leave out the D1-shaped F3 row named above until D1 is decided.
- The 139 `numbered_set_unsure` rows held as "the folder is named for the
  files' author" were not re-checked against the wider `realAuthorID`. In
  the fresh plan, check any of them that moves.

## Gaps that need an owner decision or a bigger design

### G1: per-chapter version groups (D1), about 1,180 lone rows plus 11 rows / 546 books

Each chapter was organized into its own library folder as a primary copy,
and its download-folder source became `organized_source`.

- **The copy side.** It is not grouped, because a copy with no `import` path
  row groups by its own one-file folder. It lands in `lone_chapter`.
- **The source side.** It groups, but no member is organized and primary, so
  it lands in `no_survivor`.

Options:

1. **Recommended: pair the two sides in one row** (repair plan §3.2.3).
   - Assemble C* from the copies and S* from the sources, and link them in one
     version group.
   - Pair by the added-at link (journal, then path).
   - Hold any chapter that cannot be paired (`skipped_unpaired_version`).
   - This keeps the copy's ABS item and listening progress.
   - Effort: 2 to 3 PRs (planner class, apply pairing, tests). Risk: medium
     to high. It touches version groups and apply. The `review` risk and the
     sample gate limit the damage.
2. **Merge the copy side only.** The source side stays split, and the
   existing hand-off crowns each chapter's source primary. ABS does not show
   them (they are not organized), but the library then holds N unorganized
   primaries. Effort: 1 PR. Risk: medium (many primaries nobody sees).
3. **Retire the copy side and re-organize the merged source side.** This
   makes new book ids, so each chapter's ABS item and progress are lost.
   Effort: 1 PR. Risk: high. Listeners lose their progress, and that cannot
   be undone.

### G2: ambiguous parents, 4,009 fragments

The fragment's audio is already in two or more parent books, and those
parents are duplicate copies of one another or author megarows.

1. **Recommended: run `duplicate-copies` and `folder-books` first, then plan
   again.**
   - About 1,676 fragments have only same-size duplicate parents, so they
     should resolve to one parent once the duplicates merge.
   - About 950 have one real parent plus a megarow, so they should resolve
     once `folder-books` splits the megarow.
   - Effort: 0 PRs. Two existing reviewed lane runs. Risk: low, but slow,
     because both lanes need owner review.
2. **Teach the planner to pick a parent itself.** When every candidate parent
   is in one version group with the same file count and duration, pick its
   primary. This is faster, but it duplicates `duplicate-copies`' survivor
   rules. Effort: 1 PR. Risk: medium (two copies of the survivor rules that
   can drift apart).
3. **Leave them manual.** Effort: 0. Risk: none, but 4,009 fragments stay
   unmerged.

### G3: cross-disc numbered sets, 14 rows / about 300 books, plus the disc-track sets

F2 holds the work whose discs are ripped one folder per disc, named apart
only by a number. Assembling it as one book needs three things:

- the discs grouped under their parent
- the order taken from the leading pair (disc, then track)
- a survivor elected from the renamed copies when no kept member is
  primary

Options:

1. **Recommended: repair plan §3.2.1.** Lift the scanner's
   `folderChapterBook` into `internal/chaptershape` (it already accepts
   contiguous disc-track pairs), and call it from a new `titled-folder-set`
   class that treats numbered sibling folders as discs. Copy-primary survivor
   election goes in the same PR. Effort: 2 PRs (the lift, then the class).
   Risk: medium. It adds a new apply class and shares code with the scanner.
2. **Treat numbered sibling folders as disc folders in `groupDir` only.** This
   is not enough. `numberedSets` hands disc folders to the key groups, and
   these stems ("01_001") carry no key, so nothing forms. Effort: 1 PR.
   Risk: low, but it releases nothing.
3. **Leave them held** for a merge by hand. Effort: 0. Risk: none.

### G4: misrecorded import data, 74 rows / 975 books and 16 concatenated paths

For these books the stored `import` path row names a file "<n>.mp3". The
number n equals the track count, and is the same for every member. In 16 rows
the import path also contains a second absolute library path joined onto the
first. The live `book_file` paths are clean.

These are data defects from the import step, not planner logic. 29 of the
rows also have their files missing.

1. **Recommended: make the planner fall back, read-only, and fix the
   importer step.**
   - When every member's recorded original name is the same bare number,
     order by the current file name, and require the live `track_number` to
     agree.
   - Separately, find and fix the import step that wrote a second absolute
     path into the import path, so no new rows are written that way.
   - Effort: 2 PRs. Risk: low to medium. The fallback only reads data, and
     the `track_number` check holds any set where the two orders disagree.
2. **A journaled data repair.** Rewrite the import path rows from the live
   file path. **Not recommended.** The import rows are the only record of
   where a file came from. Rewriting them destroys that provenance, even
   with a journal. Effort: 1 PR and a lane run. Risk: high.
3. **Leave them held.** Effort: 0. Risk: none.

### G5: files missing on disk, 1,338 rows / 4,785 books

The planner is right to refuse. The fix belongs in the missing-files lane:
relocate the file, or retire the stale row. A `book_file` row is never
deleted. It is repointed, or its book is retired.

1. **Recommended:** run the missing-file relocate lane over these book ids
   first. Effort: 0 PRs, one reviewed lane run. Risk: low.
2. **Leave them held.** Effort: 0. Risk: none.

### G6: time-range split names, 2 rows / 27 books

These are files named by start and end offset ("…_000m_00s__058m_32s…").
They are one work, but the leading number is the same on every file.

1. **Recommended:** read the start offset as the order key in `chapterPos`,
   with a corpus test, in a follow-up. Effort: 1 PR. Risk: low (only the
   order key changes).
2. **Merge by hand.** Effort: 2 manual merges. Risk: low.

### G7: counted parts over the duration gate, 1 row / 3 books

Each part ("N of M", with M equal to the file count) runs 120 min or more.

1. **Recommended: leave it held.** It is one row, merged by hand. Effort: 1
   manual merge. Risk: low.
2. **Exempt complete counted-part sets from the gate.** Effort: 1 PR. Risk:
   medium. It weakens the gate that keeps whole books from being merged.

### G8: `fragNumberedMin = 8`

No row in this plan is held for size, and that count means what it says.
`numberedSets` forms a set from 3 (`fragMinGroup`) numbered files with two or
more chapter keys. A set of 3 to 7 files that passes every test is still
emitted as its own row, held as `only N files`. Its files are not handed to
the key groups, so a held small set cannot hide in `lone_chapter`.
Recommended: **no change**. Revisit it only if a later plan run shows
`only N files` holds.

The size limit that does bind is `fragMinGroup = 3`, one step earlier. A
folder with only 2 numbered files never forms a set. Both files land in
`lone_chapter`: 426 folders (852 books) in this plan. Two files are no
evidence of a chapter sequence, so this PR leaves that limit alone. Those
folders are part of the `lone_chapter` census in G1. Lowering either limit
would take 1 PR. Risk: high, because a shelf of short works would be
merged into one book.

## Not changed, and why

- **The Doctor Who, Big Finish and Battlestar Galactica guards.** They are
  unchanged and still run after every rule above.
- **Survivor election and apply.** Unchanged. Every released row is still risk
  `review` and goes through the sample gate.
- **Rows in `numberedSets` held as "different authors".** These 8 rows go
  through the widened `realAuthorID` too, so their author test now ignores one
  more kind of junk.
  - A row is released only if its conflicting author is a name that cannot
    belong to a person and copies that member's own title.
  - All 8 rows were checked on 2026-12-04, using every member's title and
    author (GET only). None has that shape, so F3 releases none of them.
  - Every one of the 8 is separate books, for example a trilogy or a run of
    novels in one series, each file several hours long. They stay held.
