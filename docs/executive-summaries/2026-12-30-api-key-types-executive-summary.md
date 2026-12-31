<!-- file: docs/executive-summaries/2026-12-30-api-key-types-executive-summary.md -->
<!-- guid: 783ebcb5-3a9f-4f47-989b-7a3f880fbad4 -->

# You can tell keys apart, and shut off a whole type

## Executive summary

- The server makes some access keys by itself: one read-only key at every start, and a short-lived
  admin key after a restart. They looked exactly like keys people make.
- Each type of key now starts with its own letters, so you can see at a glance what a key is.
- One switch per type refuses every key of that type at once. Switching it off again brings them back.
- The key list no longer fills up with old automatic keys. It shows only the ones that still work, and
  only when you ask for all keys. The log keeps the rest.
- A key that has run out says "expired". Before, it still said "active".

## Before

**What it was**: Every restart added keys to the list and none ever left it. Keys that had run out
were refused, but their record was never closed, so the list called them active and expired at once.

**Why it mattered**: Nobody could get in with an expired key. But a list full of dead keys hides the
one that should not be there.

## What changed for you

Keys you already use keep working. New ones get the new letters. Expired keys, the old pile included,
are closed within minutes, and the log says they expired, so a key somebody revoked still stands out.
