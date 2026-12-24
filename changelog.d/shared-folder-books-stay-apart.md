### Fixed

#### Books that share an author's folder stay apart

A scan looked at three files to decide whether a small folder (up to 24 files) is
one book. When those three belonged to the same book, every other book in the
folder was filed into it too, often under the author's name. The other files are
now looked at as well. Two or more files of another album, or one as long as a
whole book, send the folder to the rules a bigger folder already uses, so each
book becomes its own entry. A bonus chapter, a stray tag or "(Unabridged)" on some
files does not split a book.

A single file named only by a number ("95.mp3") no longer takes its title and
series from the folder when the folder's first file belongs to another book; its
own tags name it. The same goes for importing one such file by hand.

Entries that were mixed or misnamed earlier are not changed by this.
