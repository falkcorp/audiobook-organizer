### Fixed

#### In-memory index sync errors are reported

A failed lookup while deleting a row from the in-memory index was treated as "row already gone", and a stored book file that would not decode was skipped without a word. Both are now logged and the table is marked incomplete, so reference counts fall back to the database.
