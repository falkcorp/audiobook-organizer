<!-- file: docs/executive-summaries/2026-12-29-background-tag-writer-executive-summary.md -->
<!-- guid: 565804e7-08d8-4c37-ae54-0da8341c3be1 -->

# Renames reach the audio files, without a nightly limit

## Executive summary

- Renaming or merging an author, narrator or series, and undoing it, now also changes the names in
  the audio files of every book it touches.
- The background writer no longer stops after 2,000 books. It writes until the maintenance window
  closes, or day and night when "Always allow tag writes" is on in Settings.
- Older renames are found by a check that only makes a list. Nothing on it is written until someone
  chooses the books.
- The writer does nothing on its own until a person has started it once.

## The writer

**What it was**: Changed book details were written into the files once a night, 2,000 books at most.
The number was a guess, to keep one bad night from running for hours. Books whose files were skipped
could count as written.

**The fix**: The writer goes on until nothing is left. Several changes to a book within ten minutes
become one write. It steps aside for library scans and other waiting jobs, and leaves a book alone
while someone listens to it. If the disk fills up, a write would change the sound, or 20 books in a
row fail, it stops itself for a day and says why. A book it could not finish is tried again a day
later, then at longer and longer intervals.

Books tagged `policy:no-writeback` are left alone by the writer, by bulk applies and by automatic
ones. A person's own edit of such a book still reaches its files. Other versions of the book are
written as usual.

## Older renames

**What it was**: Files of books renamed before this change keep the old names, and nothing looked
for them.

**The fix**: "Fix files that hold an old author or series" on the Repairs page reads one file of each
book and lists those that differ from the library, with the old and the new name. Books the app wrote
before are counted apart from books that still have their original tags.
