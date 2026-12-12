### Fixed

- A book's language is now stored with one spelling. Providers and file tags
  name the same language many ways, and prod held "english" (28,403 books),
  "en", "English", "eng" and the placeholder "XXX" side by side, so the
  Library's language filter listed English five times. Every book create and
  update stores the English name (`langnorm.Name`: "eng", "en-US", "english"
  become "English"). A placeholder ("XXX", "und") is cleared, and a language
  the table doesn't know is kept as sent. The metadata language tag, the
  review lane's language rule and the catalog harvest's language check now
  share one rule (`langnorm.Code`) instead of two hand-kept maps.
- The list filter `language:en` no longer matches "French" or "Slovenian" as
  a substring. A plain value that names a known language matches that
  language in any spelling; a glob, regex or unknown value still matches as
  text.
- Existing rows keep their old spelling until they are next written. A
  one-time normalize pass is a follow-up.
