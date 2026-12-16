### Fixed

- Repairs "Merge chapter files into their book" now holds a fragment (`held_title_mismatch`) when its title names a work and its single parent's title shares no word with it. A match can be right while the parent is a book assembled around another work's file. The post-#5380 prod preview found about 15 of these, for example "2021" holding a Project Hail Mary file. Titles that are only a chapter number, a placeholder or boilerplate, and hash-copy children, are exempt. The guard is re-decided at apply.
