<!-- file: docs/executive-summaries/2026-12-22-path-save-keeps-author-executive-summary.md -->
<!-- guid: 5cbe34b7-928d-4dc3-a4e9-18ef5a1ad0c4 -->

# Saving one detail of a book no longer changes its author

## Executive summary

- Saving a book's location, title or another detail now leaves its author and series alone
  unless the save is about them.
- One book is known to have shown the wrong author because of this. Its audio file was not
  changed.
- This does not repair books whose hidden author link is wrong. It stops a save from
  bringing the wrong name to the surface.

## Before

**What it was**: The app keeps both a link to a book's author and a copy of the author's
name. For some books the link points at a junk entry while the copy is right. Any save, even
one that only corrected where the book is stored, replaced the right name with the junk one.

**Why it mattered**: The book then showed its own title as its author, and writing its
details to the audio file later could have made that permanent.

## What changed

The app now updates the author or series name only when the save includes an author or a
series.
