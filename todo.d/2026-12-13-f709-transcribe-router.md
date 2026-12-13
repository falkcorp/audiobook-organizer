- [ ] **F7-09-R29** Move books' transcription dispatch onto core's
      `Router.Transcribe`. Ruling R29 kept books' own dispatch over the whisper
      adapters and instances at the flip, because `Router.Transcribe` takes one
      clip per call and has no worker-identity safety fields. Prerequisites:
      batch clips per call, and carry the worker-identity fields (or an
      equivalent safety check) in core. No private endpoint config may come
      back. Source: F7-09 rulings.md R29.
