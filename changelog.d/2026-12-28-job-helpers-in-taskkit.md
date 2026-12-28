### Changed

- The helpers running jobs still took from the old job engine (the progress reporter, the bounded item pool, the liveness stamp, the "nothing to do" log mark) now live in `internal/taskkit`, and the duplicate-key check of job parameters lives with the route checks that use it. No job body imports the old engine or the old plugin SDK any more. Nothing changes for users.
