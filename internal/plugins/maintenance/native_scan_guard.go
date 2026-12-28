// file: internal/plugins/maintenance/native_scan_guard.go
// guid: 6c0e8b3a-d417-4e92-b5f8-3a1d9e72c604

package maintenance

import "github.com/falkcorp/mediacore/tasks"

// nativeScanNotWhile holds a kind that rewrites rows a scan rewrites: the run
// stays in waiting_deps (reason not_while) while either scan kind runs, holding no
// worker, no key and no clock, and starts when it ends. books.library.scan-full is
// the full sweep's own kind and shares the scan's body and key (05-tasks 5T.8.2
// rename map rule 4), so a guard that named only books.library.scan would let a
// run start beside a full sweep. The slice is a fresh copy so a definition cannot
// alias another's.
//
// NotWhile does not cover a scan that starts later. What stops that one is the
// scan stand-down hold the live apply takes before its first write (rc.StandDown
// over the owner's scan key). Each kind this guard is wired on takes one by its own
// path: folder-cover-backfill (t6g3NativeStandDown), fs-regroup-xml
// (nativeScanStandDown), itunes-clone-into-library (t6g5NativeLease) and
// repoint-missing-to-folder-audio (t6g7NativeStandDown). The scanner's own row
// writes happen in books.library.scan-process, which claims book_files as a whole;
// a kind that writes book_files is kept apart from it by its Effects.
//
// Literals, not kindrename.ScanKind and FullSweepKind: this package may not
// import the cutover tree. TestNativeScanNotWhile_PinnedToTheRenameMap holds the
// two together.
func nativeScanNotWhile() []tasks.Kind {
	return []tasks.Kind{"books.library.scan", "books.library.scan-full"}
}
