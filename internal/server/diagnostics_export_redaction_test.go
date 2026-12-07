// file: internal/server/diagnostics_export_redaction_test.go
// version: 1.2.2
// guid: 2d6a9f13-8b47-4c20-a5e1-7f3b0c92d684
// last-edited: 2026-12-06

package server

import (
	"archive/zip"
	"context"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/diagnostics"
)

// exportFiles runs the diagnostics export as operation opID (whose actor decides
// what it may carry) and returns operations.json and logs.json.
func exportFiles(t *testing.T, f *repairsOpAccessFixture, opID string) (opsJSON, logsJSON string) {
	t.Helper()
	svc := diagnostics.NewService(f.srv.storeForWiring(), nil, "")
	holds, err := f.srv.opActorHolds(context.Background(), opID)
	require.NoError(t, err)
	zipPath, err := svc.GenerateExport(context.Background(), "general", "test", f.srv.diagnosticsExportOptionsFor(holds), nil)
	require.NoError(t, err)
	defer os.Remove(zipPath)
	r, err := zip.OpenReader(zipPath)
	require.NoError(t, err)
	defer r.Close()
	read := func(name string) string {
		for _, zf := range r.File {
			if zf.Name != name {
				continue
			}
			rc, err := zf.Open()
			require.NoError(t, err)
			defer rc.Close()
			b, err := io.ReadAll(rc)
			require.NoError(t, err)
			return string(b)
		}
		t.Fatalf("%s is not in the export", name)
		return ""
	}
	return read("operations.json"), read("logs.json")
}
