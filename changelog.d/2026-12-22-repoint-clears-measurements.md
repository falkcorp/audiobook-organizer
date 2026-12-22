### Fixed

- `books.maintenance.repoint-book-file-rows` with `replace_wrong_file` now clears what the record held from the wrong file: length, codec, fingerprint and intro transcript. Before, the other book's fingerprint stayed on the record and could match the two books as duplicates. The backfills measure the right file again; the journal keeps the old values. New store write `ModifyBookFileNewAudio`.
