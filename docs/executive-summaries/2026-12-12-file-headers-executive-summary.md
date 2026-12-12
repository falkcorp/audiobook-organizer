<!-- file: docs/executive-summaries/2026-12-12-file-headers-executive-summary.md -->
<!-- guid: 4b7be4e4-c097-4775-859b-23f6702e3430 -->

# File headers no longer carry version numbers

**Date:** 12 December 2026. One pull request. The merge commit is added when it
merges.

## Executive Summary

- Every source and document file used to start with a short header: its path,
  a version number, an id and a "last edited" date. The version and date had to
  be kept up to date by hand, which caused merge conflicts between pull requests
  and, since 7 December, a separate 1,500-file clean-up after each release.
- The version and date lines are gone from every file. The path and the id
  stay. The project's history in git already records every change to every
  file, in order, so nothing is lost.
- Nothing about how the organizer runs changes. This only affects how the code
  and documents are kept.
- Releases no longer need the follow-up header pull request, and the release
  step that tried to open it has been removed.
