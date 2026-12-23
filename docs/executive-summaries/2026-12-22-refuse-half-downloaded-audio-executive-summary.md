<!-- file: docs/executive-summaries/2026-12-22-refuse-half-downloaded-audio-executive-summary.md -->
<!-- guid: 05b54e6d-8fe4-48c9-981b-0d90c67a1028 -->

# Half-downloaded books are kept out of the library

## Executive summary

- The app now notices when part of an audio file is blank because the sound never arrived,
  and doesn't import that file or copy it into the library.
- A check of every audio file found 342 such files in 121 books. This change stops new ones.
  It does not repair those books.

## Before

**What it was** — A download program often gives a file its full size at once and fills it in
later. If the download, or a move to another disk, stops halfway, the file still shows the
right size, title and length. The app asked the download program which books were unfinished,
but that answer is missing or wrong for some of them.

**Why it mattered** — A book could look complete and go silent for minutes or hours.

## What changed

- **Scans:** a new book with a blank stretch is skipped and looked at again on the next scan,
  so it appears once the download is complete.
- **Imports:** importing such a file or folder by hand is refused, and the message says which
  file it is.
- **Library copies:** no copy of such a file is made. Books already in the app stay visible.

## What is left

- The 121 books need good copies. That is being handled separately.
