<!-- file: docs/executive-summaries/2026-12-01-stranded-downloads-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: 5d3e9b17-2c8a-4f61-9e04-7b1a6c2d8f35 -->
<!-- last-edited: 2026-12-01 -->

# Finished downloads that never reached the library can now be found and reviewed

**Date:** 1 December 2026. One pull request. The merge commit is added when it
merges.

## Executive Summary

- The download program (Deluge) is supposed to move each finished audiobook
  into a folder the organizer imports from. Some finished downloads were never
  moved. Some because Deluge lost the small file that describes the download,
  others because they finished in a folder nothing imports from. The organizer
  never saw them, so they never became books.
- The organizer could not find them either. Deluge runs in a container that
  names folders differently from the server, and the organizer took Deluge's
  folder names as they were. So it could not tell whether such a download was
  already a book, could not import it, and could not tie the book back to the
  download.
- The same naming problem weakened a safety check. The organizer keeps a list
  of folders it must never rename or rewrite because Deluge is still sharing
  the files in them. A folder Deluge names only in its container spelling was
  on that list under a name that matches nothing on the server.

## What changed

- A new setting translates Deluge's folder names to the server's. Discovery,
  the import check and the protected-folder list all use it. The protected list
  keeps Deluge's own spelling too, so it never protects less than before.
- A download whose description Deluge lost can now be tied to its book when it
  is imported, by where its files are, and only by that.
- A read-only review list shows every stranded download, sorted by what is
  wrong with it. Nothing is imported, moved or removed by it. The owner reviews
  the list first, and approved ones are imported through the existing import.

## What is left

- A scheduled version of the check, linking already-imported content of
  downloads whose description was lost, and the reverse translation when the
  organizer tells Deluge where a file moved. These are tracked as follow-ups.
