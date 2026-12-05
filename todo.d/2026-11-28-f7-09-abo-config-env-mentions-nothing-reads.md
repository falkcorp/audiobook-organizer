- [ ] **F7-09-ABO-CONFIG-MENTIONS** Several messages and comments tell an operator to name the
      operator file with `ABO_CONFIG`, but no code reads that variable: the operator file is
      `--config` only (`cmd/root.go` `--config` help says "there is no default"). The
      mentions are the HEAD-home-file refusal text (`internal/books/boot_paths.go`,
      `refuseHEADHomeFile`, which tells the operator to use "--config <file> or ABO_CONFIG"),
      the doc comments of `refuseHEADHomeFile` and `refuseHEADKeyedConfigFile`, the
      `initConfig` comment in `cmd/root.go`, and the cell that pins the refusal text
      (`internal/books/boot_paths_test.go`). Decide one way and finish it: either read
      `ABO_CONFIG` as the operator file path (a boot-input change, with its own cells and a
      line in `docs/configuration.md` and the retired-name preflight), or drop the name from
      the refusal text and the comments. Dropping it is the smaller change; reading it is a
      new setting and needs the owner.
