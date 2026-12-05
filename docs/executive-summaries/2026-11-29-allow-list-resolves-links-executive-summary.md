<!-- file: docs/executive-summaries/2026-11-29-allow-list-resolves-links-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: df6408a4-85e5-4909-8dee-1146cb1df4d1 -->
<!-- last-edited: 2026-11-29 -->

# Folder and file checks now follow shortcuts to where they really lead

**Date:** 29 November 2026. One pull request: the fix branch for the allow-list check. The PR number and merge commit are added when it merges.

## Executive Summary

- The application only reads, writes and imports files inside a short list of
  allowed places: the library folder, the registered import folders and a few
  standard locations. Every place that takes a path from a person checks it
  against that list first.
- The check compared the text of the path with the list. A shortcut (a
  symbolic link) that sits inside an allowed place but leads to somewhere
  outside it passed, so the application could be made to treat files outside
  the allowed places as part of the library.
- The check now also follows shortcuts to where they really lead, for the path
  and for each allowed place, and the path must still be inside the list.
  The same check is used by every place that gates a path, so they can no
  longer disagree with each other: import, the folder browser, marking a folder
  as excluded, editing a book's file path, moving a book, and the repair that
  re-links imported files.
- A refused path shows the usual "path not in allowed directories" message and
  nothing about where a shortcut leads; the detail is written to the server
  log for an administrator.
- A library or import folder that is itself a shortcut keeps working, because
  the allowed places are followed the same way.
- What an administrator may notice: an allowed place that is a shortcut to
  another disk or volume is now judged by where it leads. If that disk is not
  itself an allowed place, paths through it are refused until it is added as an
  import folder. A path that cannot be examined at all (a shortcut loop, or a
  folder the application may not enter) is now refused at the check instead of
  failing later.
- Not changed: the library scan still follows shortcuts to folders while it
  walks a folder; that is filed as a design question in the TODO list. The
  moment between the check and the file actually being opened is also not
  covered.
