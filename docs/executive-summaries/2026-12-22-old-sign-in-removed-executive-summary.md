<!-- file: docs/executive-summaries/2026-12-22-old-sign-in-removed-executive-summary.md -->
<!-- guid: 7d53ed22-4d88-434b-8f55-e1d8892dd167 -->

# The old sign-in code is gone

## The short version

- Accounts and sign-in moved to a new system earlier this month. Pieces of the old one were
  still in the app, unused or half-working. They are now removed.
- Nothing changes in how you sign in: user name or email, API keys, Cloudflare Access and
  Audiobookshelf apps all work as before.
- Two import tools that had silently stopped accepting anyone's account work again.

## Old account pages

**What it was** — The old addresses for signing in, changing a password or managing people still
answered, but they looked in a list of accounts that is now empty. A correct password was
refused as if it were wrong.

**What changed** — Those addresses now say plainly that they have been retired and name the
one to use. Old sign-in code that nothing could reach was deleted.

## One check instead of two for Cloudflare Access

**What it was** — A visitor arriving through Cloudflare Access was checked twice, by two pieces
of code with two separate guest lists that could disagree.

**What changed** — There is one check and one guest list. A request that carries an API key is
always treated as that key, never as the person whose browser session came along with it.

## Import tools

**What it was** — Importing listening progress from Audible, or from a master list, asks whose
progress to update. Both tools looked that person up in the old, empty list, so they turned
everyone away. No progress was written to a wrong account.

**What changed** — Both now use the real account list, and refuse the built-in system account
and any account that has been turned off.

## How it was checked

A new automated test signs in the way an Audiobookshelf app does, by user name and by email,
keeps the session going, and confirms it ends when the password changes or the account is turned
off.
