### Fixed

- A queued job could wait for hours behind a long library scan (issue #5524). Each scan batch queues the next one as its last step, and the dispatch pass woken by that enqueue raced the batch's exit: the waiting job (a dedup merge on prod) was checked while the batch still held the books write set, the batch then exited, and its successor, checked later in the same pass, took the set. Every batch boundary went the same way. Runs that are running when a dispatch pass opens now keep their write set and key for the whole pass, so the earlier job gets the set on the next pass.
