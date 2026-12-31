### Added

- When no AI service answers during AI filename parsing, the app now remembers which books are still waiting and asks again every hour, once a service is back. Before, those books were never asked about again.
- If one of your AI endpoints is the Ollama that the app manages, the app starts it when no other endpoint answers, and stops it five minutes after the last batch. It never downloads a model.

### Fixed

- An AI endpoint that accepts a request and never answers no longer uses up the whole time limit of a filename batch. The next endpoint is asked.
- A filename batch that finds every AI endpoint in a short pause after a failure waits for it (up to 90 seconds) instead of ending the run.
- The app no longer stops its Ollama while another job is still using it, and an old process id file can no longer make it stop an unrelated program.
