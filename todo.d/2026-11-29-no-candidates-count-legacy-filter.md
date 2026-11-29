- [ ] **META-NOCAND-COUNT** The review panel's "no candidates" count and the
      identification index's count still differ: the panel counts after the
      legacy-candidate filter in `internal/metafetch/cache.go` and the index
      (`ident_state.go`) counts raw stored candidates. Make both use one
      definition (apply the legacy filter on the index side, or expose the
      filtered state from the cache), then add a test that the two counts agree
      on the same fixture. Needs the metadata PR B changes to `cache.go` merged.
