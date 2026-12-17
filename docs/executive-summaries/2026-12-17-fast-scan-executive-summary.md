<!-- file: docs/executive-summaries/2026-12-17-fast-scan-executive-summary.md -->
<!-- guid: 2044152a-6b66-4d0d-ad90-768633ce3af7 -->

# Library discovery and pending folders

[Scan design](../agent-tasks/library-scan-split/README.md) · [API](../system/api.md)

## Executive Summary

- A library scan now reports what changed before metadata processing begins.
- The pending queue groups files by folder so a chapter can join its book.
- Unreadable roots are reported separately. Missing files are counted only.
- Manual imports and folder auto-scans keep their inline processing.

## Discovery

**What it was** — The library scan walked files, read tags, hashed content and saved books in one run.

**Why it mattered** — The owner had to wait for slow processing to learn how many files changed.

**The fix** — Up to eight workers compare file sizes and modification times with cached observations. A root contributes results only after a successful walk. New, changed and dirty files make up the remaining work.

## Recovery

A root checkpoint follows durable queue writes. The scheduled pending check recovers work if the process exits before enqueue. A full sweep queues every supported file. Reverting discovery restores inline scans and leaves the pending worker available to drain prior batches.

## Verification

A local warm synthetic walk of 20,000 empty files took about 36 milliseconds, excluding fixture creation. Network storage and real metadata processing were outside this measurement.
