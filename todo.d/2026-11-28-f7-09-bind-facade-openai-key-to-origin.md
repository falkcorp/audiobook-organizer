- [ ] **F7-09-N6B-FACADE-OPENAI-KEY-ORIGIN** Bind the books facade's stored OpenAI API key to
      the origin it was stored for, the way core's integrations registry binds a stored
      secret (`core/integrations/effective.go`, where a stored secret is served only while
      `SecretsOrigin` equals the effective destination signature). Today the facade path
      keeps HEAD's behaviour, unchanged from main: the key is read in
      `internal/books/appconfig/engine.go` (about lines 548-571) and sent by
      `internal/ai/register.go` (line 79), `internal/ai/openai_parser.go` (lines 338-340),
      `internal/ai/ai_metrics_models.go` (lines 119-122) and `internal/server/bench.go` (line 404) to
      whatever `OPENAI_BASE_URL` or `ABO_INTEGRATIONS_AI_OPENAI_URL` names, so an operator
      layer that moves the URL sends the stored key to the new host. Design: record the
      origin (scheme, host, port) when the key is stored, withhold the key from any request
      whose effective origin differs, and add an explicit operator opt-in setting to send
      the stored key to a different origin on purpose. Risk to name before building: an
      operator who points the base URL at their own proxy and relies on the stored key stops
      working until they set the opt-in or re-store the key, so this needs the owner's
      decision (owner item 27) and an upgrade note in `docs/configuration.md`.
