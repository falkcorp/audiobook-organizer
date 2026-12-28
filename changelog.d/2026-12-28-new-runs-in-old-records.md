### Fixed

- "Revert Metadata Fetch" accepts a fetch that ran since jobs moved to the new system. It looked the job up in the old records, found nothing, and refused.
- The ID lists behind a credits backfill's counts can be read again for a run on the new system. The route answered "not found".
- A retired version whose cleanup a later repair run finishes is recorded under the person who approved it, not as automatic.
