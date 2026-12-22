### Changed

#### Each library fix now waits only for the jobs that touch what it changes

Every fix in the Repairs list used to say it might change files, authors,
listening state, locked fields and the undo history all at once, so each one
waited behind (and held up) about 150 other kinds of job. Each fix now names
only what it really changes. A change it makes through the shared repair writer
that it did not name is stopped with an error before anything is written. A fix
that only edits its own books now waits for 14 kinds of job instead of about
150; the largest (combining split books) still waits for about 140, because it
really does touch nearly everything.

A few fixes also move users' collections, sync records or outside ids when they
combine books. They did not say so before; they do now, so those runs no
longer overlap jobs that change the same records.
