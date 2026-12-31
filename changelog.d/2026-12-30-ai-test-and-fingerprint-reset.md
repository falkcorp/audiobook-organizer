### Fixed

- "Test Connection" in the metadata settings tests the AI servers you have saved, local ones
  included, and then parses one made-up file name for real. It no longer asks for an OpenAI
  key, and it says which server answered and why a test failed.
- The fingerprint reset is refused on a server that may not decode audio. It used to clear
  every fingerprint there and queue a rescan that could only fail. A fingerprint rescan is
  refused at once with the reason, and building the fingerprint index no longer leaves a
  failed rescan behind.
