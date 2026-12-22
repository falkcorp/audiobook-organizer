<!-- file: docs/executive-summaries/2026-12-22-cleanup-jobs-check-the-audio-executive-summary.md -->
<!-- guid: 3665b76d-dc37-44fd-9ce4-e85d02c806e3 -->

# Cleanup jobs now check the audio before removing a book

December 22, 2026

## Executive Summary

- After one repair was found folding away whole books, we read 21 other jobs that can merge, trash or combine books.
- 13 of them could make a similar mistake. The other 8 were sound.
- All 13 now check the audio itself before they act, and leave a book alone when they are not sure.
- We found the gaps by reading the code. This review did not check whether any of the 13 had already removed a book by mistake.

## A name or a record is not the audio

**What it was** These jobs decided that two books were the same from titles, a single shared file, or the library's own list of files. That list can be wrong: about 7,000 books have audio on disk that the list does not mention. To such a job, those books look empty.

**Why it mattered** A real book could be sent to the trash as an "empty" or "duplicate" entry. One older cleanup deleted the duplicate's file for good because the two books had been grouped together, without comparing them.

**The fix** Anything long enough to be a whole book is never treated as a loose chapter. A book whose audio is not on the list is held for a person to look at. The one cleanup that deletes files now does so only when the copy being kept is exactly the same, byte for byte. Three older cleanups that used to run for real by default now only show what they would do, unless told otherwise.

**What we added next** Looking back, automatic merging had put 44 books in the trash even though the copy it kept was missing or incomplete. Another job is restoring them. Automatic merging now also checks that every file of both copies is really on disk and the right size. If not, a person decides. It was already off on this server, and it is now off by default everywhere.
