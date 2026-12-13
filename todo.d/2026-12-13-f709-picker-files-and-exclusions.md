- [ ] **F7-09-PICKER** (needs an owner ruling) The server folder picker lost
      three things at the flip. It now lists over core's
      `GET /api/core/v1/library/browse`, which returns directories only, with
      no exclusion flag and no disk figures.
      - The "Import Audiobook File" dialog cannot list or pick a file. A file
        can only be imported by typing its path.
      - An excluded folder is not marked, so "Include in scan" is never offered
        in the picker. "Exclude from scan" still works.
      - The disk-space chips are gone.

      Suggested fix: add a books route that decorates a listing inside a root.
      It would return the files (name and size) and the exclusion flags, using
      `roots.ExcludedAmong`, which exists and has no caller. Then have
      `web/src/services/libraryBrowse.ts` merge that into core's listing.
      Browsing outside the roots stays operator-only (R23).

      The e2e tests covering these are `test.fixme` in `file-browser.spec.ts`
      and `import-audiobook-file.spec.ts`.
