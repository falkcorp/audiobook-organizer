- [ ] **SCAN-STAMP-2FILE** A two-file book folder is grouped as a directory book
      with no `SegmentFiles` (`groupFilesIntoBooks` only runs multi-file detection
      at 3+ files) and never reaches the scan-cache write-back, so its files are
      never stamped and every discovery queues the folder again. Find the path it
      takes (a fixture with two chapter files under `newSplitFolderFixture` shows
      it) and stamp its files the way `writeBackSegmentScanCache` does for 3+.
      Found 2026-12-21 while fixing the re-queue of ~298k unchanged files.
