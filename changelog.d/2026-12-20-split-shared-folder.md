### Fixed

- Splitting several books out of one folder, one book at a time ("split to one book"), was refused at the second book with `split_path_taken`: the folder was already the source's path or the first split-out book's. A multi-file split whose folder is taken now gives the new book its first file's path instead (the way the scanner keeps sub-grouped books of one folder apart). It is still refused when that path is taken too.
