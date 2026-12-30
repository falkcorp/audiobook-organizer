### Changed

#### The scanner tests run about three times faster

`internal/scanner`'s suite took 10 to 25 minutes in one process and ran past its
25-minute limit on a busy machine. It started the real ffprobe about 4,400 times
on placeholder files, waited out the fixed pauses between AI batches, and read 5 MB
sparse files byte by byte. Tests now get ffprobe's answer for a placeholder at
once (`internal/testutil/quickprobe`, checked against the real tool), use short
pauses, and write small fixtures. No test was removed or skipped.
