### Removed

#### The two iTunes relink jobs, the iTunes MCP bridge and unused iTunes storage calls

`relink-missing-to-itunes` pointed a book at a file under the iTunes folder when the
title at the start of a file name matched. Some files there hold another book's audio,
so a run could attach the wrong recording. The job is gone, with `relink-report`, which
listed what it would do. Past runs still show in history under their old names.

Also removed: the iTunes MCP server script and the `mtls-bridge` command that carried it,
and nine store methods with no production caller (iTunes library fingerprints, deferred
iTunes path updates, the "dirty", "purge pending" and "synced" sync states). Nothing
stored on books is deleted, and no guard that protects the iTunes folder changed.
