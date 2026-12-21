### Fixed

- Dedup and embedding jobs again end with their own closing line (the
  OpenAI batch id, "Dry-run — …", the target model, LSH counts) instead of a
  generic count list, and that line is the summary shown under the finished
  job. A job that writes its own summary no longer has it replaced by the
  automatic one.
