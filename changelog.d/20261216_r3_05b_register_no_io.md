### Changed

#### R3: books' Register does no I/O; `audiobook-organizer openapi`

- Books' `Register` now keeps the SDK's side-effect rule (06 §6.4.1): it
  writes nothing through the store, touches no file and starts no goroutine.
  `TestRegisterDoesNoIO` pins it around a real boot.
- What it used to do there moves to the start: the HNSW clean-stop marker is
  taken by a new first start hook, `books.hnsw-claim`; the server's
  rate-limiter sweepers start and the managed binaries (fpcalc, Ollama) are
  looked up in `Server.StartHook`; the file I/O pool's workers and the ops
  registry's activity-mirror drain start with their first job.
- A clean-stop marker that may still vouch now fails the start (the first
  hook) rather than `app.New`; the outcome for the operator is the same.
- New `audiobook-organizer openapi [--out file]` writes books' OpenAPI
  document from `app.Describe`, which runs over books with no store and no
  I/O (`TestDescribeOverBooksDoesNoIO`). Books serves no native route yet, so
  the document has no paths.
- NewServer still builds HEAD's services in `Register`: the task definitions
  registered there at P6 are built over them, so moving the construction
  into a start hook would need lazy lookups, which the R3-05 brief rules out.
