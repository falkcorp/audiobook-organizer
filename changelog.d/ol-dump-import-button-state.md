### Fixed

#### Settings — "Import to Local DB" stays disabled for the whole import and after a reload

The Open Library import button found its running op by the legacy short type
`ol_dump_import`, but a server-loaded op's `type` is the def id's tail
(`import`). So "Importing..." was never restored after a reload, and after a
click the 3-second poll re-enabled the button mid-import once the server's copy
of the op replaced the placeholder. It now matches on `def_id`
(`openlibrary.import`), shares the download button's tracking, and shows an
error alert when the import fails. The redundant `startPolling` call after
`wrapTrigger` (which toasted "started" twice) is gone.
