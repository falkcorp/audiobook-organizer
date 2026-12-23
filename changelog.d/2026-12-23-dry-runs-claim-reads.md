### Changed

#### Previews no longer wait for repairs and fixes to finish

A preview (the check you run before a repair or fix, which shows what it would
change) only reads the library, but it used to wait in line behind every repair
or fix that was changing the same things, and those then waited behind it in
turn. Previews of these jobs now run beside them:

- every repair on the Repairs page (repair previews still run one at a time
  among themselves);
- eighteen fix jobs that the grouped "Check" runs preview: the author clean-ups
  (joined names, stripped names, missing author records, authors from folder
  names, production companies as authors, joined narrators, swapped author and
  narrator, "read by" narrators), the two title fixes, the series clean-up, the
  version group fixes (primary copy, groups, primary flags, repointing), tag
  backfill, identifiers from file names, and recounting book totals.

Each of these previews was run against a test library where it found work, and
checked to write nothing. Applying works as before. A repair checks each change
again just before writing it and skips one that no longer matches its preview;
a fix job works out its changes afresh when it runs for real, so a preview that
ran beside a writer can at most show a slightly older picture. Other jobs'
previews still wait as before until each one has been checked the same way.
