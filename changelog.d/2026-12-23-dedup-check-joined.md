### Fixed

- The dedup check after a file or folder import, and after "Save to Files" renames a book, no longer runs on a goroutine nothing waited for. It now ends before the call returns, stops when the request or operation is cancelled, and logs its error. With `dedup.on_import_via_scheduler` off (the default), those calls now take as long as the check does.
