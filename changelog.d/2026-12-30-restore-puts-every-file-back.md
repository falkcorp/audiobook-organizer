### Fixed

- "Restore database to before this run" now puts back every file that moved since then, whichever job moved it. Before, files moved by "Organize Library", by a bulk tag write-back or by a rename after new metadata stayed at their new places, and the restored library pointed at the old ones. (issue 5928)
- The offer keeps working after an app update that leaves the database format alone. Before, every update ended it, although the restore point was kept for 7 days.
- A run that copied books in from an import folder can be restored. The copies stay on disk, and the preview counts them.
- The preview lists the other runs whose work is lost too. It said "No other run has written since that point" even when some had.
- A change that cannot be undone on its own no longer blocks the restore when it is only in the database, which is replaced as a whole.
- A restore refuses to start while another job is writing to the library, and names that job.
- An organize or bulk tag write-back run can be undone from the Activity page: its changes are now recorded under the run itself.
