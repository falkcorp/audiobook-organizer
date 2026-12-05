// file: internal/deluge/download_locations_test.go
// version: 1.0.0
// guid: 8e2c5b70-4a19-4d63-9f87-1b6d0c3e7a25
// last-edited: 2026-12-03

package deluge

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
)

func TestDownloadLocationsContext_RequestsTheTwoSettings(t *testing.T) {
	rec := &rpcRecorder{handler: func(rpcRequest, int) (string, string) {
		return `{"download_location":"/bt/incomplete","move_completed_path":"/bt/complete"}`, ""
	}}
	c := rec.serve(t)
	got, err := c.DownloadLocationsContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Incomplete != "/bt/incomplete" || got.Completed != "/bt/complete" {
		t.Errorf("got %+v", got)
	}
	req := rec.calls[0]
	if req.Method != "core.get_config_values" {
		t.Fatalf("method %s", req.Method)
	}
	if !reflect.DeepEqual(asStrings(t, req.Params[0]), downloadLocationKeys) {
		t.Errorf("params = %v, want the two location keys", req.Params[0])
	}
}

// A setting Deluge leaves out, or sends as something else, is empty, never a
// guess.
func TestDownloadLocationsContext_MissingOrNonTextIsEmpty(t *testing.T) {
	rec := &rpcRecorder{handler: func(rpcRequest, int) (string, string) {
		return `{"download_location":null,"move_completed_path":7}`, ""
	}}
	got, err := rec.serve(t).DownloadLocationsContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got != (DownloadLocations{}) {
		t.Errorf("got %+v, want empty", got)
	}
}

func TestDownloadLocationsContext_RPCErrorIsAnError(t *testing.T) {
	rec := &rpcRecorder{handler: func(rpcRequest, int) (string, string) { return "", "boom" }}
	if _, err := rec.serve(t).DownloadLocationsContext(context.Background()); err == nil {
		t.Fatal("an RPC error must be an error, not an empty answer")
	}
}

func TestTorrentContentPath(t *testing.T) {
	save := filepath.Join("bt", "complete")
	p, ok := TorrentContentPath(save, "Knightfall")
	if !ok || p != filepath.Join(save, "Knightfall") {
		t.Errorf("got %q %v", p, ok)
	}
	for _, name := range []string{"", ".", "..", "a/b"} {
		if _, ok := TorrentContentPath(save, name); ok {
			t.Errorf("name %q must be refused", name)
		}
	}
	if _, ok := TorrentContentPath("", "Knightfall"); ok {
		t.Error("no save path must be refused")
	}
}
