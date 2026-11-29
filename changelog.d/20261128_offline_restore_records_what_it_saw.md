### Added

- An offline restore (`storage restore-offline`) now writes down, in its own journal, what it found: whether the state directory shows this host has served as the identity build, whether the store it replaced held accounts or a serving boot's marker, whether the store it placed did, both stores' install IDs, the archive's ID, the placed store's generation and, for a checkpoint, the journal position the checkpoint recorded. It reads only whether those rows exist, never what is in them, and records no verdict. Nothing reads this record yet, so restoring still behaves exactly as before: the next release reads it on the first start after a restore and decides whether the restore hooks must run (API keys re-confirmed, sessions ended).
- A fact the restore could not read is recorded as unreadable, not as absent. A restore staged online gathers none of these facts, and its record stays marked as owing the hooks.
- A restore made to escape a failed checkpoint restore writes down what it saw before it sets anything aside, and an escape interrupted and run again keeps that first reading, together with what the failed restore had seen, rather than reading the now-empty path again.

### Known gap

- A restore made before this change records none of this. Anyone who restored a backup taken after the identity flip onto a new host, or over a store that had served, with an earlier build should restore again with this build, or rotate their API keys; the record cannot be rebuilt afterwards. An archive's journal position and the audit high-water mark are not available to an offline restore and are recorded as not recorded, never as zero.
