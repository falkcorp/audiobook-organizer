<!-- file: docs/executive-summaries/2026-12-22-tag-writes-check-the-audio-executive-summary.md -->
<!-- guid: f063e073-0468-4671-ada9-a6443e4b3ce4 -->

# Writing tags can no longer damage a book's audio

## Executive summary

- When the app writes a title, author or cover into an audio file, it now checks that the
  audio is still exactly the same before it replaces the old file. If not, the old file stays.
- A book whose audio is already damaged is no longer retagged. The failure names the file
  instead of hiding the problem.
- This does not repair books that were damaged earlier.

## Before

**What it was** — The app tagged a copy of each file and swapped the copy in. The tag library
it uses says a save worked even when the disk was full and part of the file was never written.

**Why it mattered** — A good book could have been replaced by one that shows the right title
and length but plays nothing. A handful of books in the library have this kind of damage. Most
date from April 2026, when the app still wrote tags straight into the file.

## What changed

- **Check before swapping:** the new copy is fully saved to disk, then its audio is compared
  with the original's. Any difference, and the copy is thrown away.
- **Damaged books are reported:** a book whose index no longer matches its audio is left alone
  and shown as failed.

## What is left

- Books damaged earlier need a good copy put in their place. That is being handled separately.
