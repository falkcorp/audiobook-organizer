### Fixed

- Settings > Updates: the "Check now" poll no longer leaves a timer and status reads running after the panel closes. The wait between status reads is cleared on unmount and the poll stops there (memory-leak scan finding on #5324).
