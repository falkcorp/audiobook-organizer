### Fixed

#### Clear the open code scanning alerts

- `ClassListSummary.Page` computed `offset+limit`, which wraps for a limit near
  the largest int and panicked. The HTTP route caps the limit at 1,000, so no
  request could reach it.
- The search index stager was handed a stored value in the field meant for the
  end of a range delete, where only the operation kind kept it out of an error
  message. Each write now says what the stager may see, and a value is not part
  of it.
- The CodeQL path models still named `fileops.ValidateUserPath`, which is gone.
  They now name its replacement, `roots.Service.AllowedPath`, and its siblings.
- The redirect check in the Cloudflare Access recovery and the config undo list
  are written so CodeQL can see they are safe. No behavior change.
