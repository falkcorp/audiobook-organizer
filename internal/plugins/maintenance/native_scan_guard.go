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
// repoint-missing-to-folder-audio (t6g7NativeStandDown).
//
// Neither covers the scan's folder batches (books.library.scan-process), where the
// scanner's own row writes happen: they run under a key of their own and may start
// at any time. A batch does NOT claim book_files, files, authors or series as a
// whole: core dispatches it by what its Subjects return (its folders and its books
// by id), so it runs beside a kind that does, on purpose (owner rule: every job
// runs beside every other as long as they touch different books). What keeps the
// two apart is the lock on each book both write (internal/booklock). A kind that
// decides by what NO book holds (a free path, an unused narrator) has no book to
// lock, and holds the batches down as well: standDownScan.
//
// Literals, not kindrename.ScanKind and FullSweepKind: this package may not
// import the cutover tree. TestNativeScanNotWhile_PinnedToTheRenameMap holds the
// two together.
func nativeScanNotWhile() []tasks.Kind {
	return []tasks.Kind{"books.library.scan", "books.library.scan-full"}
}

// ScanBatchesKey is the concurrency key of the scan's folder batches and of a
// folder import, the one definition of it that the stand-downs use. The server's
// TestScanBatchesKey_IsTheKeyBatchesAndImportRunUnder holds it to both kinds.
const ScanBatchesKey tasks.Key = "books.library.scan-process"

// standDownScan holds the whole scan down as one hold: its walk (walk, the key of
// the library scan kinds) and its folder batches. A batch that is running is
// stopped and queued again; new ones wait until Release.
func standDownScan(rc *tasks.RC, walk tasks.Key) (tasks.Hold, error) {
	w, err := rc.StandDown(walk)
	if err != nil {
		return nil, err
	}
	b, err := rc.StandDown(ScanBatchesKey)
	if err != nil {
		w.Release()
		return nil, err
	}
	return scanHold{walk: w, batches: b}, nil
}

type scanHold struct{ walk, batches tasks.Hold }

func (h scanHold) Release() {
	h.batches.Release()
	h.walk.Release()
}

func (h scanHold) Renew() error {
	if err := h.walk.Renew(); err != nil {
		return err
	}
	return h.batches.Renew()
}
