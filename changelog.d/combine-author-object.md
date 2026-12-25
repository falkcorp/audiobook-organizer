### Fixed

#### Combined books show the author the combine set

Combining several entries into one book with a chosen author linked the right
author, but left the author name stored inside the book record as it was. Pages
that read that stored name kept showing the old one. The combine now updates
both, and undoing it puts both back.

For books combined earlier, "Author/narrator credits backfill" refreshes the
stored name. It used to hold these books because the combine locks the author it
sets. It now lets a pure refresh through when the lock names the linked author.
Every other locked author stays untouched.
