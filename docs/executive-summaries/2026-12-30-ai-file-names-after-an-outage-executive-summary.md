<!-- file: docs/executive-summaries/2026-12-30-ai-file-names-after-an-outage-executive-summary.md -->
<!-- guid: 5c7a1848-363e-4794-bca2-23f8b829c702 -->

# Books Get Their AI Details Even After an Outage

## Executive summary

- When a scan adds a new book, the app can ask an AI service to work out details
  such as the author, series and narrator from the file name.
- It asks only once, when the book is added. If no AI service answered at that
  moment, the book was never asked about again and kept its gaps.
- The app now remembers those books and asks again every hour, once a service is
  available.
- If you let the app manage a local AI program (Ollama), it can now start that
  program by itself when no other service answers.

## What you may notice

- "AI Filename Parsing" can appear in the job list without a scan before it. That
  is the app catching up.
- Its result line can say that some books are still waiting for an answer.
- A service that stops responding no longer holds up the others. The app moves
  on to the next one.

## What it will not do

- It does not replace details a book already has, and it does not fill in a
  detail you cleared while the book was waiting.
- It does not download an AI model by itself.
- Books missed in outages before this change are not on the list. The app did
  not record them at the time.
