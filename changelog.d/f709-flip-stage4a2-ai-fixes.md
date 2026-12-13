### Fixed

#### AI flip follow-ups (F7-09 flip, stage 4a.2)

- The HNSW snapshot import moved from books' Register into the derived
  `hnsw` index's Load, which runs at the kernel's Run step (3a) after the
  integration instances load (ruling R27). The clean-stop marker is now
  checked against the router's embedding model, so a change of embedding
  model between boots is detected: the snapshot is reconciled and the
  index's build is owed. The kernel asks for start time for step (3a)
  itself ("kernel: run derived indexes").
- Core's AI `TextRequest` gained optional `PromptCacheKey` and `User`,
  which the OpenAI-compatible adapter sends as `prompt_cache_key` and
  `user` (ruling R28). Books' synchronous AI features send HEAD's keys and
  user tags again (`audiobook-filename-parser-v1` ... with `ao-metadata`,
  and `audiobook-metadata-score-v1` with `ao-metadata-review`).
- Books registers the `books.whisper_local` AI adapter over HEAD's
  uv/openai-whisper launcher (`transcribe.LocalRunner`), so the instance M6
  writes for a HEAD `local_process` endpoint now builds.
- Deluge's centralize and link-backfill tasks read the library root from
  their dependencies (`KindDeps.RootDir`) again, and centralize hands it to
  the import (`ImportOptions.Root`), instead of reading the process-global
  root that stage 3 switched them to. `TestDelugeKinds_WritesThroughShell`
  passes again.
