- [ ] **CUTOVER-TRANSPORT-INJECT** Stop the `internal/books/cutover` tests from
      swapping `http.DefaultTransport`; inject the client through `app.Options`.
      Three tests still assign the global:
      - `registered_reach_eval_test.go:1321` (`hermeticOutbound`)
      - `registered_harness_test.go:756` (owner-boot Access transport)
      - `reach_status_class_test.go:249` (self-test of the restore)
      None of them can race today:
      - The swaps are installed before the boot and restored after `h.Stop`.
      - The production clients they feed copy the default transport once, at
        construction: `core/updater/github/github.go:142` and
        `core/integrations/providerhttp/registry.go:94`.
      They are still a process-wide write and the same pattern as the
      books-test race that #5126 fixed. Today's guard
      (`internal/books/no_default_transport_swap_test.go`) does not cover
      `cutover/`.
      Plan:
      1. Add an `app.Options` field, e.g. `OutboundTransport http.RoundTripper`.
         nil means today's clone of the default.
      2. Thread it to the updater's GitHub client and the providerhttp registry
         in place of their `http.DefaultTransport` clone.
      3. Thread it to the Access key fetch the owner-boot harness fakes.
      4. Pass the fake transport through the option in the three tests.
      5. Delete the swaps, and widen the AST guard to `internal/books/...`.
