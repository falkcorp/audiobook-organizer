// file: internal/books/diagnostics_sections.go
// version: 1.0.0
// guid: a4d81f6c-3b29-4e07-9c5a-71e2b0d8f346
// last-edited: 2026-12-09

package books

import (
	"slices"

	coredx "github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/rbac"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/server"
)

// diagnosticsAtom is the atom whose route requirement gates books' diagnostics
// sections: HEAD's export routes were settings.manage routes.
const diagnosticsAtom = "settings.manage"

// exportAtoms is the atom table in the form books' diagnostics sections read
// it (server.ExportAtom): each atom with the core scopes a viewer must all hold
// for it. server cannot import this table, hence the copy.
func exportAtoms() []server.ExportAtom {
	table := AtomTable()
	out := make([]server.ExportAtom, 0, len(table))
	for _, a := range table {
		out = append(out, server.ExportAtom{Atom: auth.Permission(a.Name), Scopes: slices.Clone(a.Scopes)})
	}
	return out
}

// diagnosticsPerm is every books section's Perm: the diagnostics atom's route
// requirement, HEAD's gate on starting and downloading its export.
func diagnosticsPerm() rbac.Requirement {
	for _, a := range AtomTable() {
		if a.Name == diagnosticsAtom {
			return a.Route
		}
	}
	return rbac.Requirement{} // a zero Perm: Registrar.Diagnostics refuses it
}

// diagnosticsSections is books' sections of core's diagnostics bundle over the
// server m holds (Registrar.Diagnostics, F8-04a). They resolve the server when
// a section is written, so a section written before the server is built fails
// rather than writing anything.
func (m *booksModule) diagnosticsSections() []coredx.Section {
	return server.DiagnosticsSections(m.srv.Load, diagnosticsPerm(), exportAtoms)
}

// libraryRootName is the name the diagnostics bundle writes a location under
// the library root as: "<root:library>".
const libraryRootName = "library"

// diagnosticsRoots is app.Options.DiagnosticsRoots: the configured library
// root (config root_dir), read when the kernel asks. Every other location,
// import paths included, is written "<path>": the safe side.
func diagnosticsRoots() []coredx.PathRoot {
	root := config.Snapshot().RootDir // one read: the test and the value agree
	if root == "" {
		return nil
	}
	return []coredx.PathRoot{{Name: libraryRootName, Path: root}}
}
