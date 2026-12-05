### Fixed

- The Cloudflare fake in the books boot tests no longer replaces `http.DefaultTransport`; the server now takes an optional HTTP client for its Cloudflare API clients (`server.WithCloudflareHTTPClient`, nil keeps the default client), so a test's cleanup can no longer race a background guest-access revoke. Test-only: production still builds the same default client.
