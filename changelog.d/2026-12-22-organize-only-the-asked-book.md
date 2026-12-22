### Fixed

#### Organizing a book no longer renames its other copy

Organizing a book whose files are in a protected folder (an import or iTunes
path) used to switch to that book's library copy and rename the copy's files
instead. The copy was recognized by the hash it inherited when it was made, not
by the files it holds now, so a restored original could rename a copy that
plays another book's audio. Organize and its preview now leave the copy alone:
when it is already in place the answer is "already organized" and names it, and
otherwise the request is refused with a message naming the copy
(`library_copy_exists`, HTTP 409). Organize the copy itself, or move it to the
trash first when it is the wrong one, and the original is then organized on its
own.
