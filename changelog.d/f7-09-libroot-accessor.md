### Changed

#### One accessor for the library root directory (F7-09 dark pre-PR)

Every production reader of the library root (`root_dir`) now calls
`libroot.Dir()` from the new leaf package `internal/libroot` instead of reading
`config.AppConfig.RootDir` or `config.Snapshot().RootDir` directly. 131 reads in
76 files moved (125 direct selectors by an AST codemod, plus 6 snapshot-local
reads by hand). Until the F7-09 flip `Dir()` answers the same AppConfig value
under the config read lock (`config.LibraryRootDir`), so behaviour does not
change. At the flip books installs the library's own root reader with
`libroot.Install`, and the flip no longer has to touch the readers.
`libroot.SetForTest(t, dir)` overrides the root for one test. The AppConfig
ratchet ceilings drop to the new counts.
