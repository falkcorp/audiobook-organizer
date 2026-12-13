- [ ] **F7-09-GB-ROWS** Retire the books schema rows
      `modules.books.metadata.google_books_daily_limit` and
      `google_books_background_daily_limit`, together with `config.Config`'s
      unread `GoogleBooksDailyLimit` and `GoogleBooksBackgroundDailyLimit`.
      This can only happen in a release after the flip: M6 reads the rows at
      cutover, and appconfig refuses a row that names no Config field. The
      google-books instance's `Limits.Daily` holds the values now.
