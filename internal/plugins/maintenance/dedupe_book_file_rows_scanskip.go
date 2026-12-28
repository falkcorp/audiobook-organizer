// file: internal/plugins/maintenance/dedupe_book_file_rows_scanskip.go
// guid: 2cef26a5-915a-407d-aed3-57fbea59e139

package maintenance

import (
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

const (
	decisionModeScanSkip   = "scan_skip"
	decisionModeScanUnskip = "scan_unskip"
	decisionWouldSkipScan  = "would-skip-in-scans"
	decisionSkippedInScans = "skipped-in-scans"
	decisionWouldScanAgain = "would-scan-again"
	decisionScannedAgain   = "scanned-again"
)

// skipRemovedFilesInScans records the rows of a finished removal (those in gone)
// whose file is still on disk, so the next scan does not add the file to the book
// again (database.ScanSkip).
func skipRemovedFilesInScans(w database.ScanSkipWriter, opID string, rows []database.BookFile, gone map[string]bool) error {
	var skips []database.ScanSkip
	for _, r := range rows {
		if !gone[r.ID] {
			continue
		}
		// The size on disk, not the row's: that is what a scan will see.
		fi, err := os.Stat(r.FilePath)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		skips = append(skips, database.ScanSkip{Path: r.FilePath, Size: fi.Size(), OpID: opID,
			Reason: "row " + r.ID + " taken off book " + r.BookID})
	}
	if len(skips) == 0 {
		return nil
	}
	return w.AddScanSkips(skips)
}

// scanSkipListStore is what the skip_paths and unskip_paths modes use.
type scanSkipListStore interface {
	database.ScanSkipWriter
	BookFilesAtPath(path string) ([]database.BookFile, error)
}

// finishScanSkipPaths runs the skip_paths / unskip_paths modes and reports them
// like a removal. The lists are typed by an operator, so they are walked in order
// without a pool.
func (p *Plugin) finishScanSkipPaths(store scanSkipListStore, params DedupeBookFileRowsParams, opID, reportPath string, reporter taskkit.Reporter) error {
	decisions := scanSkipPaths(store, params, opID)
	counts := map[string]int{}
	for _, d := range decisions {
		counts[d.Action]++
	}
	note := p.emitRowDecisions(decisions, decisionsReportPath(reportPath), reporter)
	summary := fmt.Sprintf("dedupe-book-file-rows skip_paths/unskip_paths: %d would be skipped in scans, %d skipped in scans, %d would be scanned again, %d scanned again, %d left alone, %d failed | %s",
		counts[decisionWouldSkipScan], counts[decisionSkippedInScans], counts[decisionWouldScanAgain], counts[decisionScannedAgain],
		counts[decisionSkip], counts[decisionFailed], note)
	_ = reporter.Log(slog.LevelInfo, summary)
	_ = reporter.UpdateProgress(1, 1, summary)
	if n := counts[decisionFailed]; n > 0 {
		return fmt.Errorf("dedupe-book-file-rows: %d path(s) failed: %s", n, summary)
	}
	return nil
}

func scanSkipPaths(store scanSkipListStore, params DedupeBookFileRowsParams, opID string) []bookFileRowDecision {
	var out []bookFileRowDecision
	for _, path := range cleanPathList(params.SkipPaths) {
		d := bookFileRowDecision{Mode: decisionModeScanSkip, Action: decisionSkip, Path: path}
		fi, err := os.Stat(path)
		switch {
		case !filepath.IsAbs(path):
			d.Reason = "not an absolute path"
		case err != nil:
			d.Reason = "no file to skip: " + err.Error()
		case !fi.Mode().IsRegular():
			d.Reason = "not a file"
		default:
			d.Size = fi.Size()
			rows, rerr := store.BookFilesAtPath(path)
			switch {
			case rerr != nil:
				d.Action, d.Reason = decisionFailed, rerr.Error()
			case len(rows) > 0:
				d.BookID, d.Reason = rows[0].BookID, "row "+rows[0].ID+" still names this file"
			case !params.Apply:
				d.Action = decisionWouldSkipScan
			default:
				d.Action = decisionSkippedInScans
				if aerr := store.AddScanSkips([]database.ScanSkip{{Path: path, Size: fi.Size(), OpID: opID, Reason: "skip_paths"}}); aerr != nil {
					d.Action, d.Reason = decisionFailed, aerr.Error()
				}
			}
		}
		out = append(out, d)
	}
	for _, path := range cleanPathList(params.UnskipPaths) {
		d := bookFileRowDecision{Mode: decisionModeScanUnskip, Action: decisionWouldScanAgain, Path: path}
		if params.Apply {
			d.Action = decisionScannedAgain
			if err := store.RemoveScanSkips([]string{path}); err != nil {
				d.Action, d.Reason = decisionFailed, err.Error()
			}
		}
		out = append(out, d)
	}
	return out
}

// cleanPathList drops blanks and repeats. Paths are not trimmed: a file name may
// end in a space.
func cleanPathList(paths []string) []string {
	var out []string
	for _, p := range paths {
		if strings.TrimSpace(p) != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// checkScanSkipModes refuses skip lists mixed with a mode that removes or restores
// rows, and a path on both lists.
func (p DedupeBookFileRowsParams) checkScanSkipModes() error {
	if len(p.SkipPaths)+len(p.UnskipPaths) == 0 {
		return nil
	}
	if len(p.RemoveRowIDs) > 0 || p.CrossFolder || p.RestoreFromOp != "" || len(p.BookIDs) > 0 {
		return errors.New("dedupe-book-file-rows: skip_paths and unskip_paths cannot be combined with another mode")
	}
	for _, path := range p.SkipPaths {
		if slices.Contains(p.UnskipPaths, path) {
			return fmt.Errorf("dedupe-book-file-rows: %s is in both skip_paths and unskip_paths", path)
		}
	}
	return nil
}
