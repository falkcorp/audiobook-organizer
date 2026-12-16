<!-- file: docs/system/r4-release-note.md -->
<!-- guid: 94b88451-7cf1-431f-be26-e321d18878df -->

# Release notes: R4 (the new interface shell)

## New page addresses

The web app now runs inside the platform's interface shell. The library pages
moved under `/books/...`. Old addresses and bookmarks still work: the server
answers them with a redirect (HTTP 302) to the new page, so nothing needs to
be updated by hand, but new bookmarks should use the new addresses.

| Former address | New address |
| --- | --- |
| `/library`, `/works`, `/files`, `/series`, `/authors`, `/playlists`, `/collections`, `/versions`, `/fingerprints`, `/review` (and their sub-pages) | the same path under `/books/`, e.g. `/library/123` → `/books/library/123` |
| `/dedup`, `/dedup/labels`, `/authors/dedup`, `/books/dedup` (each former tab) | the matching lane of `/books/review` |
| `/operations` | `/activity` |
| `/diagnostics` | `/system` |
| `/settings?tab=<panel>` | `/settings/books.<panel>` |
| `/m/...` (the phone app) | `/books/m/...` |

## Preferences that reset once

The theme (light or dark) is kept. Seven interface preferences start from
their defaults once after this upgrade, because the shell stores them under
new names: the Activity page's source filter, its pinned operations, table
column layouts, dismissed announcements, the welcome wizard's "done" mark,
the collapsed state of the operations indicator, and "show advanced
settings". Set them again once; they stick from then on.

## Also in this release

- Books can be hidden from other users, and books marked explicit are hidden
  by default (a per-user filter shows them).
- Audible genres and separate authors are sent to Audiobookshelf.
- Books imported as one book per chapter file are matched to their parent
  more reliably by the repair that combines them.
- The unused operation "child mode" (running an operation in a separate
  process) is removed.
- A storage refusal for a store past its upgrade floor that skipped a required
  step now says what is missing instead of "below its upgrade floor".

## Upgrading

R4 needs R3 or later (v0.234.0+), which needs v0.233.0 first; see the R3
release note. Rollback to v0.234.1 is supported: R4 raises no store level.
