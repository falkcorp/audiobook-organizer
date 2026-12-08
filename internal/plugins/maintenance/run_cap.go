// file: internal/plugins/maintenance/run_cap.go
// version: 1.0.0
// guid: bb6e00d8-1398-4211-95fe-7efd7c895899
// last-edited: 2026-12-08

package maintenance

import (
	"encoding/json"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/operations/runcap"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/tasks"
)

// The capped maintenance ops (series-denumber, rewrite-path-prefix,
// split-joined-narrators, build-folder-book-files, fs-regroup-xml,
// merge-same-path-dupes) take a run-size cap that is a canary or a sample. A
// re-run after an interrupted apply took the cap again from what was left, so
// the operator who approved N got up to 2N; they were ResumeDrop for that. Each
// now counts the slots it spends against the cap in a runcap.Budget, which
// checkpoints the count, and resumes with what is left: HEAD ResumeRestart (the
// registry merges the checkpoint into params), native ResumeContinue
// (rc.Restore). These two helpers are the shells' half of that.

// headRunCap takes the spent count a HEAD resume carries in params (runcap.
// ParamKey) out of raw, before the op decodes its own params, and pairs it with
// the reporter's checkpoint.
func headRunCap(raw json.RawMessage, reporter sdk.Reporter) (runcap.Resume, json.RawMessage, error) {
	applied, rest, err := runcap.FromParams(raw)
	if err != nil {
		return runcap.Resume{}, raw, fmt.Errorf("invalid params: %w", err)
	}
	return runcap.Resume{Applied: applied, Save: reporter.Checkpoint}, rest, nil
}

// nativeRunCap restores the spent count a native run checkpointed and pairs it
// with the run's checkpoint.
func nativeRunCap(rc *tasks.RC) (runcap.Resume, error) {
	applied, err := runcap.FromRestore(rc.Restore)
	if err != nil {
		return runcap.Resume{}, err
	}
	return runcap.Resume{Applied: applied, Save: rc.Checkpoint}, nil
}

// writeReportFileResumable writes a report, or, for an attempt that continues
// one which already applied something (runcap.Budget.Resumed), appends to it:
// the report the first attempt wrote is the record of what it did, and the
// resumed attempt's own table follows it under its own header line.
func writeReportFileResumable(path string, data []byte, appendTo bool) error {
	if !appendTo {
		return library.WriteReportFile(path, data, library.FileMode)
	}
	f, err := library.OpenReportFile(path, library.FileMode, library.ReportAppend)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}
