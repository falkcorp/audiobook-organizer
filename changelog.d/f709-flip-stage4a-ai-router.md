### Changed

#### AI runs on core's router (F7-09 flip, stage 4a)

- Every AI feature (filename and audiobook parsing, cover art and cover
  text, author and metadata review, dedup embeddings and review, AI scan
  pipelines, diagnostics, transcription batches) calls books' AI layer
  (`internal/books/aicall`) on core's AI router, built from the
  integrations registry. Batch results are applied by registered batch
  apply tasks with declared effects; the batch poller is gone.
- `internal/aidispatch`, `internal/ai`'s client half and
  `internal/ai/aijobs` are deleted. `internal/ai/resultjournal` stays.
  Transcription's endpoint health and slot tracking moved into
  `internal/transcribe`.
- `/ai/capabilities`, `/ai/endpoints/status`, `/ai/backends/status`,
  `/ai/backends/pull-model` and `/ai/test-connection` read the core router
  and registry (ruling R8). Without a router they answer 503.
  `/ai/backends/status` now returns one row per enabled local
  `core.openai_compat` instance (`{backends:[{ref,name,url,reachable,...}]}`);
  the SPA follows in stage 4c.
- Diagnostics AI submission and `HasAIParsing` gate on the AI layer being
  enabled, not on an OpenAI key.

### Removed

#### HEAD's AI metric families

- `ai_requests_total`, `ai_request_duration_seconds`, `ai_tokens_total`,
  `ai_failures_total`, every `ai_dispatch_*` family and
  `ai_backend_available` are gone. Core's `audiobook_organizer_ai_*`
  families replace them; `ai_parse_results_total` stays.
- Release note: `AudiobookOrganizerAIFailureRatioHigh` now groups by
  `capability` and counts every non-`ok` class, including `bad_output`
  (ruling R11). `AudiobookOrganizerBackendUnavailable` fires on
  `audiobook_organizer_ai_endpoint_benched == 1` for 10 minutes. The AI
  Grafana dashboard reads the new families. Update any local panel or
  alert that charts the old names.
