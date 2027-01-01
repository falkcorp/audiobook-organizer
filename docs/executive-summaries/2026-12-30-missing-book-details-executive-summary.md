<!-- file: docs/executive-summaries/2026-12-30-missing-book-details-executive-summary.md -->
<!-- guid: 50e50900-541a-4533-866b-91b9201bf1f7 -->

# Missing descriptions and other book details

**What was wrong.** Some books showed no description, narrator, year or cover even though the app had
everything it needed to look them up. A job that fills those details existed, but it only ran when
someone started it by hand. Each earlier fix handled one detail at a time, so another one always
turned out to be missing later.

**What changed.**

- One job now fills every blank detail Audible knows, for every book with an Audible number, and it can
  run by itself every six hours. It doesn't put back a value a person took away.
- Some books carry the number of another recording, or of the same recording in another country's
  store. The job now corrects the number when the narrator and the length prove which one is right. The
  others are listed for a person to look at.
- New books with a clearly fitting match get their details without waiting for someone to approve it.
- An automatic check now fails if Audible sends a detail that the app neither fills nor leaves out on
  purpose.

- When a wrong number is corrected, the description and cover that came from the wrong one are replaced
  too.
- The search for missing numbers turns down a match read by someone else, or one whose length is more
  than five minutes off. Tested before it was switched on, it dropped all 62 wrong matches of the earlier
  version.
- Scans keep a description that is stored inside the audio file.

**The result (December 31).** The first run over the whole library filled more than 6,400 details on about
1,800 books. It corrected 233 wrong numbers and added 322 missing ones. Afterwards, 207 descriptions and
16 covers that belonged to another volume were replaced. Every change was read back, and no audio file was
touched.

**What you may notice.** Three jobs now run by themselves: saved matches every two hours, and the search
for missing numbers and the Audible fill every six hours. For a book with an Audible number, Audible's
full description can replace a shorter one. The old text stays in the book's history.

**What is left.** About 3,500 entries have a number that doesn't fit and no provable right one, so they
were left alone. Books without a certain match still need a person to choose one.
