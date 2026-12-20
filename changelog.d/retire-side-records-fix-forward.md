### Fixed

- Main CI after the side-records cutover (18i): tests that read run state or results through the retired legacy store now use the core run checkpoint and result rows; dead `IsTerminalV2Status` removed; layering, deadcode and log-guard entries for the new packages.
