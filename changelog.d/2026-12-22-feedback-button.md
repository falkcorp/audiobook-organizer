### Added

#### Send feedback from inside the app

Everyone who can open the library now has a "Send feedback" button in the top bar, and in the phone app. They pick problem, idea or question and write a message; the owner gets it as an issue in a private GitHub repository, with the sender's username, the page they were on, the app version and their browser.

What someone types is kept in their browser until the server has stored it, and the server stores a report before it says it was received. If GitHub cannot be reached, or delivery is not set up yet, reports wait on the server and are retried. When one has been waiting for more than 15 minutes, the owner sees a banner saying why.

To turn delivery on, set `ABO_BOOKS_FEEDBACK_GITHUB_REPO` (`owner/name`) and `ABO_BOOKS_FEEDBACK_GITHUB_TOKEN` in the server's environment. The token needs read and write on issues in that one repository. The server checks that the repository is private and files nothing in a public one. New routes: `POST /api/v1/feedback` and `GET /api/v1/feedback/status`.
