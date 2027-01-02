<!-- file: docs/executive-summaries/2027-01-02-priority-1-file-and-tag-fixes-executive-summary.md -->
<!-- guid: 1955b9c3-dbca-4516-b8c2-77c4ef20b15e -->

# Writing to audio files and moving them is safer

## Executive summary

- **Tags are not lost quietly.** When the app wrote details into an M4B file, a tag from another
  program could disappear. The app now compares before and after, and leaves the file alone if
  something would be lost.
- **Slow writes count.** A very large book could be written correctly and still be reported as
  failed. Long writes now get the time they need.
- **Very large files get a clear answer.** The app cannot write tags into a file over 2 GiB. It now
  says so and leaves the file as it was. Those books stay without the new tags in the file.
- **A book keeps its right length** when only the size of its file changes.
- **Two entries, one file.** Setting a broken book aside, switching a book's version and adding late
  files no longer move a file that another book uses.
- **Duplicates are named.** When a matched book is not added because the library already has the same
  file, the app says which book that is and lists the pair as duplicates.
- **Series numbers in Audiobookshelf.** The number is also written under the name Audiobookshelf
  reads from files. Files written earlier get it the next time their details change.

Books that already lost a tag or have a wrong length are not repaired by this change.
