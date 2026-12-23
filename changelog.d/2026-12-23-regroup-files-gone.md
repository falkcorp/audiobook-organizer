### Changed

- The folder-group scan makes no review card when fewer than two of a folder's books still have a file: there is nothing left to compare or combine, and the missing files are handled by the missing-file repair. The scan's log counts them as `files-gone`.
- Copies of one whole book that are kept in two folders, or filed under two titles with the same title in their tags, are suggested as "Link as versions" when they run to the same second. They were "not enough evidence" before.
