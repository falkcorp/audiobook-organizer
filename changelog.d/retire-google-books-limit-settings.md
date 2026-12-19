### Removed

#### The two old Google Books daily-limit settings

`google_books_daily_limit` and `google_books_background_daily_limit` (stored as
`modules.books.metadata.google_books_daily_limit` and
`modules.books.metadata.google_books_background_daily_limit`) are gone. Nothing
has read them since the integrations flip in v0.233.0: the daily total and the
background cap live on the google-books integration instance's daily limit,
and that upgrade carried any value they held. A stored row for either is kept
and ignored at startup with a warning, never refused. The old environment
names and config-file keys warn with the reason, and a settings update that
names either is refused with the same reason. `google_books_fallback_daily_limit`
stays: a negative value still turns the candidate fetch's Google Books step off.
