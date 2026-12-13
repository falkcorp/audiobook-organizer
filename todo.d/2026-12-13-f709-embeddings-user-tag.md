- [ ] **F7-09-EMBED-USER** Restore the `User: "ao-embeddings"` tag on embedding
      requests. HEAD sent it, but core's `EmbedRequest` has no `User` field.
      R28 added `PromptCacheKey` and `User` to `TextRequest` only. Add an
      optional `User` to core's `EmbedRequest`, have the openai-compatible
      adapter send it, and have books set it. Source: F7-09 stage 4a2 report.
