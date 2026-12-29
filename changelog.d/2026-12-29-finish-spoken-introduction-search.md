### Changed

- Search by the spoken introduction: a stand-in title that a source failed to answer now waits 6 hours, then 1, 3 and 7 days, before it is asked again, so a long Audible outage no longer re-asks every affected book on each run. "Search again" still asks at once. (issue 5924)
- A renamed work folder or file is searched under its new name right away instead of after the old name's answer ages out. (issue 5924)
- The bulk fetch and the unattended single-book fetches no longer ask Google Books. Its small daily allowance goes to books whose every search title was already tried on Audible, and its answers were never applied by those jobs. (issue 5924)
- Open Library, like Google Books, is now held back until a book's search titles have all been asked. (issue 5924)
- The Whisper workers report the language they transcribe in, and it is stored with each file's transcript. Workers need a restart on the new script to report it. (issue 5924)

### Fixed

- When two editions share the title heard in the introduction, the automatic match picks the one whose author agrees instead of skipping the book. (issue 5924)
