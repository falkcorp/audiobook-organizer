### Changed

Per-book locking is now the default for every task that writes books: a kind either declares per-book locks or states, in its own definition, why it must hold the whole run. The list of exceptions moved out of a test table into each kind, and a guard test keeps it from growing.
