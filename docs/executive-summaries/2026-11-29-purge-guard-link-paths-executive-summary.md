<!-- file: docs/executive-summaries/2026-11-29-purge-guard-link-paths-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: d636b62a-d0c1-429e-ba42-0a72a7e4e5fb -->
<!-- last-edited: 2026-11-29 -->

# The "is another book still using this file?" check now reads shortcuts the way the computer does

**Date:** 29 November 2026. Fixes a gap that could have deleted a file another
book was still playing. No library file was deleted by it; the gap was found
by review and a test, not by a loss.

## Executive Summary

- Before the system deletes a file that belongs to a removed copy of a book, it
  checks whether another book still plays that file, directly or through a
  shortcut (a symbolic link). A second check, used by the repair jobs, protects
  the iTunes folder and the owner-managed franchises the same way.
- Both checks read a shortcut's address as plain text. When the address went
  up a level ("..") after passing through another shortcut, the text reading
  and the real answer differed. The computer follows the first shortcut and
  then goes up from where it landed; the checks went up from where the
  shortcut itself sat. So a shortcut could reach a file the check never looked
  at, and the delete check could say "nobody else uses this" when somebody did.
- Both checks now follow the address one step at a time, as the computer does.
  When the address cannot be followed at all (it goes up from a folder that is
  not there), the delete check keeps the file it would have kept before, and the
  repair check holds the book back instead of guessing. Everything either check
  protected before it still protects; the fix only adds places it looks.

## What you need to do

Nothing. The change ships with the next release.

## What to keep in mind

- Some books in a repair run may now be held back as "could not be read"
  where they were silently cleared before. That is the intended direction: the
  check would rather hold a book back than guess about a path it cannot follow.
  Those books are listed with the reason.
- No shortcut is rewritten or removed by this change.
