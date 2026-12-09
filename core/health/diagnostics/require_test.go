// file: core/health/diagnostics/require_test.go
// version: 1.0.0
// guid: f18d56ac-1b31-4d45-a853-4f2d46364e0a
// last-edited: 2026-12-09

package diagnostics_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/rbac"
)

// narrowing is a section that narrowed its rows for the viewer and records on
// the writer what it read as held.
func narrowing(name string, perm rbac.Requirement, require ...rbac.Permission) diagnostics.Section {
	return diagnostics.Section{Name: name, Perm: perm, Write: func(_ context.Context, w diagnostics.Writer, _ diagnostics.Viewer) error {
		if err := diagnostics.RequireOnDownload(w, require...); err != nil {
			return err
		}
		return w.JSON("rows.json", []string{"Selina", "Harvey"})
	}}
}

func sectionPerm(t *testing.T, m diagnostics.Manifest, name string) diagnostics.PermSpec {
	t.Helper()
	for _, s := range m.Sections {
		if s.Name == name {
			return s.Perm
		}
	}
	t.Fatalf("section %s not in the manifest %+v", name, m.Sections)
	return diagnostics.PermSpec{}
}

// TestRequireOnDownload_RecordedAndRechecked (F8-04a): a section that records
// permissions with RequireOnDownload is recorded in the manifest as its Perm
// AND them, and the download serves it only to a downloader who holds them
// all now; a section that recorded nothing keeps its Perm alone.
func TestRequireOnDownload_RecordedAndRechecked(t *testing.T) {
	f := newFixture(t)
	e := f.exporter(viewerOf("core:system.manage", "core:users.manage", "books:organize"), diagnostics.CoreSources{}, contributor{
		narrowing("books.operations", manage, "core:users.manage", "books:organize", "core:users.manage"),
		narrowing("books.plain", manage),
		narrowing("books.public", rbac.Public, "core:users.manage"),
	})
	res, err := f.build(e, "run-require", diagnostics.ExportParams{ActorID: "bruce"})
	if err != nil {
		t.Fatal(err)
	}
	m := manifestOf(t, f.zipFiles(res.File))
	if len(m.Errors) != 0 {
		t.Fatalf("section errors: %+v", m.Errors)
	}
	if got := sectionPerm(t, m, "books.operations"); got.Kind != "all_of" || !slices.Equal(got.Perms, []string{"core:system.manage", "core:users.manage", "books:organize"}) {
		t.Errorf("books.operations recorded %+v, want all_of its Perm and the two required, once each", got)
	}
	if got := sectionPerm(t, m, "books.plain"); got.Kind != "all_of" || !slices.Equal(got.Perms, []string{"core:system.manage"}) {
		t.Errorf("books.plain recorded %+v, want its Perm alone", got)
	}
	if got := sectionPerm(t, m, "books.public"); got.Kind != "all_of" || !slices.Equal(got.Perms, []string{"core:users.manage"}) {
		t.Errorf("books.public recorded %+v, want all_of the required permission", got)
	}

	stream := func(held ...rbac.Permission) diagnostics.Manifest {
		t.Helper()
		b, err := diagnostics.OpenBundle(f.root, res.File, 0, fixedNow.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = b.Close() }()
		var buf bytes.Buffer
		if _, err := b.Stream(&buf, func(p rbac.Permission) bool { return slices.Contains(held, p) }); err != nil {
			t.Fatal(err)
		}
		files := unzip(t, buf.Bytes())
		got := manifestOf(t, files)
		for _, s := range got.Sections {
			if !strings.HasPrefix(s.Name, "books.") {
				continue
			}
			if _, ok := files[s.Name+"/rows.json"]; !ok {
				t.Errorf("listed section %s has no file", s.Name)
			}
		}
		return got
	}
	listed := func(m diagnostics.Manifest) []string {
		var out []string
		for _, s := range m.Sections {
			if strings.HasPrefix(s.Name, "books.") {
				out = append(out, s.Name)
			}
		}
		return out
	}

	// The builder's own set: everything.
	if got := listed(stream("core:system.manage", "core:users.manage", "books:organize")); !slices.Equal(got, []string{"books.operations", "books.plain", "books.public"}) {
		t.Errorf("a downloader holding every recorded permission got %v", got)
	}
	// One recorded permission short: the narrowed section is left out.
	if got := listed(stream("core:system.manage", "core:users.manage")); !slices.Equal(got, []string{"books.plain", "books.public"}) {
		t.Errorf("a downloader without books:organize got %v", got)
	}
	if got := listed(stream("core:system.manage")); !slices.Equal(got, []string{"books.plain"}) {
		t.Errorf("a downloader with core:system.manage alone got %v", got)
	}
}

// TestRequireOnDownload_FailsClosed: a writer that is not the bundle's, an
// empty permission and a section whose Perm is AnyOf are refused, and the
// refused section is an error in the manifest.
func TestRequireOnDownload_FailsClosed(t *testing.T) {
	if err := diagnostics.RequireOnDownload(nil, "core:users.manage"); !errors.Is(err, diagnostics.ErrNoDownloadRequirement) {
		t.Errorf("a foreign writer: err = %v", err)
	}

	f := newFixture(t)
	e := f.exporter(viewerOf("core:system.manage", "core:users.manage"), diagnostics.CoreSources{}, contributor{
		narrowing("books.anyof", rbac.AnyOf("core:system.manage", "core:users.manage"), "core:users.manage"),
		narrowing("books.empty", manage, ""),
	})
	res, err := f.build(e, "run-refuse", diagnostics.ExportParams{ActorID: "bruce"})
	if err != nil {
		t.Fatal(err)
	}
	files := f.zipFiles(res.File)
	m := manifestOf(t, files)
	if len(m.Errors) != 2 {
		t.Fatalf("errors = %+v, want both sections refused", m.Errors)
	}
	for _, name := range []string{"books.anyof/rows.json", "books.empty/rows.json"} {
		if _, ok := files[name]; ok {
			t.Errorf("%s was written after its requirement was refused", name)
		}
	}
}
