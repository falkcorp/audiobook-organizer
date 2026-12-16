### Fixed

#### Main's red layering guard and jobs-writes allowance check

`internal/audience` now has its layer (3, domain) in the layering guard, and
the jobs-writes oracle drops its `prometheus.Counter.Inc` allowance, which no
job reaches now that the reporter's own activity mirror is not walked.
