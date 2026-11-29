### Fixed

- The purge guard and the iTunes/franchise guard now read a symbolic link's address the way the operating system does, so an address that goes up a level after passing through another link can no longer hide the file it reaches. Before, a purge could delete a file another book plays. A link address that cannot be followed keeps what the guards protected before, and the repair guard holds such a book back as unreadable.
