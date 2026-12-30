### Changed

#### CI compiles without debugger data

Go jobs in CI no longer write debugger data that nothing there reads. A cold build
of the largest test package takes 15% less time, its biggest compile needs 7.0 GiB
of memory instead of 8.6, and its build cache is 17% smaller. Frontend CI and the
nightly run no longer save a separate 1 GB Go cache (#5938).
