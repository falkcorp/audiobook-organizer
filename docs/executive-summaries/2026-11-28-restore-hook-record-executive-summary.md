<!-- file: docs/executive-summaries/2026-11-28-restore-hook-record-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: 70b43c53-6ac7-46c1-84c6-479ad8592640 -->
<!-- last-edited: 2026-11-28 -->

# A restore now reliably runs its clean-up steps

**Date:** 28 November 2026. One pull request: the fix branch for the restore completion note (#5105 on the repository). The merge commit is added when it merges.

## Executive Summary

- After data is restored from a backup, the system runs a short set of clean-up
  steps: it signs people out where their access may have changed, it re-checks
  who holds which role, and it writes audit records of what it did. It also
  writes a note that the steps finished, so that it does not repeat them on
  the next start.
- That note was not tied to the particular restore that wrote it. In rare
  situations it could be taken for the note of a different restore, and the
  clean-up steps would then not run when they should have.
- Each restore now writes its note under that restore's own name. A note that
  carries a different name, or no name, is left alone and ignored, and the
  clean-up steps run. The system logs a warning that names the restore.
- Restores are now named with a longer, random label, so no two restores share
  one. Labels written by earlier versions still work.
- A restore that has no usable name is now refused with a clear error, and its
  clean-up steps do not start. Running them without a name could sign people
  out twice or write audit records twice.
- An installation whose store was replaced outside the restore flow (data put
  in place by hand, a damaged record of where the data lives, or a restore that
  was refused at start-up and left in place) while running the build between
  the identity flip and this fix will see the effect after the upgrade,
  and again after restoring a backup taken after such a replacement: its API
  keys are refused, every user is signed out, and pending invite links,
  password-reset and other temporary sign-in links, and unused bootstrap
  tokens stop working. An administrator signs in and re-enables each API
  key, and new links are sent where needed. The start-up log says how many keys
  are affected. After upgrading, take a fresh backup and prefer it.
  Installations whose store was not replaced that way see nothing.
- Nothing changes in everyday use. Backups, restores and the clean-up steps
  work as before.

## The note that says a restore finished

**What it was.** The note that records the clean-up steps as finished sat with
the restored data and did not say which restore it belonged to.

**Why it mattered.** A restore could be treated as already cleaned up when it
was not. People who should have been signed out could stay signed in, and the
audit trail could miss records of the restore.

**The fix.** The note now names the restore that wrote it, and the system only
believes a note that names the restore it is looking at.

## How restores are named

**What it was.** A restore's name had a short random part.

**Why it mattered.** The name is what ties a restore to its note and to the
clean-up run that a crash resumes, so it should not be confusable with any
other restore's name.

**The fix.** The random part is now 128 bits, from the system's secure random
source, and one function makes the name for every way of starting a restore.

## A restore with no name

**What it was.** If a restore reached the start-up steps with no name, the
system carried on with notes that nothing could match.

**Why it mattered.** Some clean-up steps cannot safely be repeated: a second run
could sign people out again or add the audit records twice.

**The fix.** Such a restore is refused at the start with a named error, and the
clean-up steps do not run.

## What an installation affected by the upgrade will see

**What it was.** Before this fix, the finished-note carried no restore name.
This build does not trust such a note, so the clean-up steps run once more for
the restore it describes.

**Why it mattered.** With the earlier restore's details no longer to hand, the
clean-up steps take the cautious route for every account on the installation,
not only for administrators.

**What happens.** On the first start after the upgrade, and again after
restoring a backup taken after such a replacement, API keys are refused, every
user is signed out, and pending invite links, password-reset and other
temporary sign-in links, and unused bootstrap tokens stop working.
An administrator signs in and re-enables each key; people sign in again and
new links are sent where needed. After upgrading, take a fresh backup and
prefer it: restoring a backup taken before the upgrade repeats this, until the
restore it describes is cleared from the history.

## What was checked

- New tests cover each case above, including a restore interrupted partway and
  started again, and a start-up after an older version's notes, where each key,
  session and sign-out is checked by name; a start-up with nothing to repeat is
  checked to change nothing.
- Each protection was deliberately broken once to confirm a named test fails.
