### Fixed

- The purge guard and the iTunes/franchise guard now resolve a symlink's target the way the operating system does: a `..` after a linked folder is applied to that folder's real location, not collapsed as text beside the link. A link such as `sub/../x` could previously hide the file it reaches from both guards, so a purge could delete a file another book plays.
