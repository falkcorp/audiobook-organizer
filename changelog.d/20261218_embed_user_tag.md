### Fixed

- Embedding requests carry the `ao-embeddings` user tag again: core's `EmbedRequest` gained an optional `User`, the OpenAI-compatible adapter sends it, and books sets it on live and batch embeddings (lost at the F7-09 flip).
