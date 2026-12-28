### Fixed

#### Tags another program stored in lower case are replaced, not doubled

Some M4B files name a custom tag "publisher" or "series" in lower case. Writing
the tag added a second one beside it, the old value kept winning, and the book
was reported as failed. A write now replaces such a tag.
