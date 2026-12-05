<!-- file: docs/executive-summaries/2026-12-04-write-back-rename-needs-organize-executive-summary.md -->
<!-- version: 0.3.0 -->
<!-- guid: 8a4d6e21-5c93-4b07-b1f8-3e72d09c5a46 -->
<!-- last-edited: 2026-12-04 -->

# Saving or applying book information no longer lets a limited user move or rename files

**Date:** 4 December 2026. One pull request, PR #5211. The merge commit is added
when it merges.

## Executive Summary

- The organizer has two separate permissions that sound similar. One lets a
  person edit a book's information (title, author, narrator and so on) and
  write it into the audio files' tags. The other lets a person move and rename
  the files themselves. The first was never meant to include the second.
- Several ways of saving or applying book information could also move or rename
  files, and checked only the first permission. A person who could edit
  information but not organize files could still get files renamed, either by
  asking for it or by applying information while the library's "rename files
  after applying" setting was on.
- Every such path now checks the second permission before it moves anything.
  A person without it still gets their information saved and their tags
  written. The files stay where they are, and the answer says so.
- Whether files may be renamed is now decided once, at the moment the person
  asks, and travels with the work. It is saved with the queued job, so a job
  that waits for a library scan, or is picked up again after a restart, cannot
  rename files for someone who was not allowed to.
- The same rule now covers the general-purpose ways of starting and retrying
  background jobs, not only the buttons in the web pages. The newer task
  system's routes for resuming or finishing an interrupted job judge it by the
  settings it was started with.
- Administrators and editors lose nothing: both roles hold both permissions.
  Scheduled and system runs are not affected.
- Checked with automated tests on every route, including tests that fail when
  the key checks are removed. The tests confirm the decision reaches
  the work that would rename files. They do not rename files on a real disk.

## Moving files needed a permission that saving information did not check

**What it was.** Saving information to files (one book, a batch, or the whole
library) could be told to also reorganize the files. The pages offering that
only required the permission to edit information. Moving files is a bigger
power, because it changes where a book lives on disk and what its file is
called.

**Why it mattered.** A user trusted only to fix titles and tags could rename or
move files. Renaming is hard to undo if other tools, such as a podcast app or a
download client, point at the old names.

**The fix.** Every route that can move files now also requires the permission to
organize files, and the pages stop offering the option to people who lack it.
Plain tag edits need only the original permission, as before.

## The library's rename setting was read too late

**What it was.** The library has a setting that renames files automatically
after information is applied. The code that applies information read that
setting at the very end, after it had stopped knowing who asked. So a person
without the organize permission could still have files renamed just because the
setting was on.

**Why it mattered.** The same applied to work that waited. Applying information
to a book the scanner is busy with is queued and finished later, sometimes after
a restart, with nobody asking at that point.

**The fix.** The decision "may this person's request rename files" is made when
the request arrives and is passed along explicitly. It is saved with the queued
job and the saved job record, and restored after a restart. Someone without
permission gets the information and tags saved, no rename, and a note in the
answer saying the rename was skipped and why.

## The general ways of starting and resuming jobs skipped the check

**What it was.** Background jobs can also be started or retried through
general-purpose routes that are not tied to one page. Those routes asked what a
job's settings requested, but a job that said nothing about renaming was judged
by the library setting at that moment, and that setting can change before the
job actually runs. Separately, the newer task system's route for resuming or
finishing an interrupted job did not look at what the job was started with.

**Why it mattered.** A limited user could start or resume a job that would
rename files once the setting was switched on, or resume one an administrator
had started with renaming turned on.

**The fix.** When a limited user starts or retries such a job, the system now
records "no renaming" in the job itself, so a later change of the setting
cannot override it, and the answer tells them the rename was skipped. A user
with the organize permission gets the setting's own behavior, as before. A job
that was stored without any such decision can only be resumed by someone with
the organize permission, and the task system's resume and finish routes now
check the job's own stored settings.

## A loophole found in review, and closed

A security review found a way around the check. A request could list the same
setting twice in different capital letters, for example "rename" turned on and
"RENAME" turned off. The permission check read one of them and the job that
actually ran read the other, so a limited user could be judged as only editing
tags while the job still moved files. Requests like that are now refused
outright with a message naming the two entries, and a saved job that already
contains such a pair can only be continued by someone with the organize
permission. Two smaller gaps of the same kind were closed with it: a job that
was resumed after a restart could forget whether renaming had been allowed, and
the newer task system's workers did not always receive that decision. The
change that carries it is covered by new tests built from the reviewer's own
examples. A job that was already saved with such a pair, and would have been
picked up again automatically after a restart, is no longer picked up: it is
marked as failed with a message saying why, and whoever wants it done starts it
again.

## What is left

- The newer task system still refuses to start these file-moving jobs through
  its own start route at all. Teaching that route to judge job settings, and to
  record the decision as the other routes now do, is tracked as a follow-up.
- A limited user who now gets a successful, tags-only run where they used to get
  a refusal is a deliberate change. It matches how the web pages already behave.
