<!-- file: docs/executive-summaries/2027-01-02-platform-core-own-project-executive-summary.md -->
<!-- guid: 37b688c6-a24e-4fa0-85f5-899bcdfc94b1 -->

# The Engine Under the App Is Now Its Own Project

## Executive summary

- The app runs on a general engine that handles sign-in, settings, background
  jobs, backups, storage and the frame of the web pages. Until now that engine
  lived inside the audiobook project.
- It is now a separate public project called mediacore, with its own history,
  tests and releases. Anyone may use it freely.
- The audiobook app uses a fixed, published version of it, 0.4.0, which is the
  same code it ran on before.

## Why it matters

- Another app can be built on the same engine without copying the audiobook code.
- An engine change is tested and released by itself before the audiobook app
  takes it, so each app update says exactly which engine it contains.

## What did not change

- Your library, settings, accounts and backups are untouched.
- The app looks and behaves the same.
- The audiobook app keeps its own license: free for noncommercial use.
