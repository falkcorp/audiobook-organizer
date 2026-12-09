// file: internal/diagnostics/dxtest/dxtest.go
// version: 1.0.0
// guid: 0b7d4e19-c2a6-4f38-9e51-6a8f13d72c40
// last-edited: 2026-12-09

// Package dxtest builds real diagnostics bundles over books' sections for
// tests: core's own exporter (mediacore/health/diagnostics) writes the zip, so
// a test reads exactly the bytes a run would produce, after core's redaction,
// and can download it as another reader to check the recorded requirements.
package dxtest

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"slices"
	"testing"
	"time"

	coredx "github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/tasks"
)

// Actor is the user every bundle is built for.
const Actor = "bruce"

// runID names every bundle's file.
const runID = "run-hush"

type contributor []coredx.Section

func (c contributor) Sections() []coredx.Section { return c }

// Bundle is one built bundle.
type Bundle struct {
	t    testing.TB
	root *os.Root
	file string
	// Files are the zip's entries by path ("<section>/<name>").
	Files map[string]string
	// Manifest is the bundle's manifest, with each section's recorded Perm.
	Manifest coredx.Manifest
}

// Build writes a bundle of sections for a viewer holding exactly perms (and
// every scope with core:admin), restricted to want when it is not empty. The
// build must succeed. Core's own sections are written too, with no sources.
func Build(t testing.TB, sections []coredx.Section, perms []string, want ...string) *Bundle {
	t.Helper()
	b, err := TryBuild(t, sections, perms, want...)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return b
}

// TryBuild is Build returning the build's error.
func TryBuild(t testing.TB, sections []coredx.Section, perms []string, want ...string) (*Bundle, error) {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	e, err := coredx.New(coredx.Config{
		Root: coredx.DirOf(root),
		ViewerFor: func(_ context.Context, a tasks.Actor) (coredx.Viewer, error) {
			return coredx.ViewerOf(a.UserID, perms), nil
		},
		Contributors: []coredx.Contributor{contributor(sections)},
		App:          "audiobook-organizer",
		Version:      "test",
	})
	if err != nil {
		t.Fatalf("diagnostics.New: %v", err)
	}
	snapshot := slices.Clone(perms)
	if len(snapshot) == 0 {
		snapshot = []string{"core:system.manage"}
	}
	res, err := e.Build(context.Background(), runID, tasks.Actor{UserID: Actor, AuthMethod: "session"},
		coredx.ExportParams{ActorID: Actor, Perms: snapshot, Sections: want}, nil)
	if err != nil {
		return nil, err
	}
	b := &Bundle{t: t, root: root, file: res.File}
	b.Files, b.Manifest = b.read()
	return b, nil
}

// Download streams the bundle to a downloader who holds exactly perms (and
// every scope with core:admin), as core's download route does, and returns the
// entries served and the sections the download left out.
func (b *Bundle) Download(perms ...string) (files map[string]string, omitted []string) {
	b.t.Helper()
	v := coredx.ViewerOf(Actor, perms)
	var buf bytes.Buffer
	bd, err := coredx.OpenBundle(b.root, b.file, 0, time.Now())
	if err != nil {
		b.t.Fatalf("open bundle: %v", err)
	}
	defer bd.Close()
	omitted, err = bd.Stream(&buf, v.Can)
	if err != nil {
		b.t.Fatalf("stream bundle: %v", err)
	}
	files, _ = readZip(b.t, buf.Bytes())
	return files, omitted
}

func (b *Bundle) read() (map[string]string, coredx.Manifest) {
	b.t.Helper()
	f, err := b.root.Open(b.file)
	if err != nil {
		b.t.Fatalf("open %s: %v", b.file, err)
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		b.t.Fatal(err)
	}
	return readZip(b.t, raw)
}

func readZip(t testing.TB, raw []byte) (map[string]string, coredx.Manifest) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("read zip: %v", err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name] = string(data)
	}
	var m coredx.Manifest
	if raw, ok := out[coredx.ManifestFile]; ok {
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatalf("manifest: %v", err)
		}
	}
	return out, m
}
