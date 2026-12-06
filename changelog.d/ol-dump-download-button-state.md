### Fixed

#### Settings — "Download Latest Dumps" stays disabled and shows progress while the download runs

The Open Library dump button only disabled itself for the instant the start
request was in flight, then went straight back to "Download Latest Dumps" while
the enqueued `openlibrary.download` operation kept running, inviting a second
click. It now reads "Downloading… N%" (byte progress from
`/openlibrary/status`) and stays disabled until the operation ends. The state
is derived from the operations store (a queued or running
`openlibrary.download` op) and the status endpoint, so it survives a page
reload. A failed or cancelled download shows an error alert. The start call now
goes through `wrapTrigger`, so the bell shows the download immediately.
