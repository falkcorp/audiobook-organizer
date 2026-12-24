// file: internal/server/diagnostics_sections.go
// guid: 6e2a9c47-1f83-4d5b-b0e6-27c4d8a13f95

package server

import (
	"context"
	"errors"

	coredx "github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/rbac"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics"
)

// ExportAtom is one row of books' atom table as the diagnostics sections read
// it: the HEAD permission atom the bundle narrows by and the core scopes a
// viewer must ALL hold to hold it. The table is books' (internal/books/atoms.go)
// and books imports this package, so it reaches the sections through
// DiagnosticsSections rather than by import.
type ExportAtom struct {
	Atom   auth.Permission
	Scopes []rbac.Permission
}

// errSectionsNoServer is a books section written before the books server is
// built: the section fails (the bundle lists it as failed), never written
// without its narrowing.
var errSectionsNoServer = errors.New("server: the diagnostics section ran before the books server was built")

// errSectionsNoAtoms is a books section given no atom table: without it the
// viewer's core scopes cannot be translated to the atoms the bundle narrows by.
var errSectionsNoAtoms = errors.New("server: the diagnostics sections have no atom table to translate the viewer's scopes")

// DiagnosticsSections is books' sections of core's diagnostics bundle
// (core.diagnostics.export, F8-04a): HEAD's whole diagnostics zip, written over
// the server get resolves when a section is written (nil until the server
// exists) and narrowed per bundle to what its viewer may read. perm is every
// section's requirement, HEAD's export route gate (the settings.manage atom's
// route requirement). atoms is books' atom table, read when a section is
// written.
//
// The viewer is core's: the run's actor as core resolves it now (Interactive
// only for a session start), capped by the start request's permission
// snapshot. diagnosticsNarrowing turns it into HEAD's atoms, so every row HEAD
// withheld from a reader is withheld from the same reader here.
func DiagnosticsSections(get func() *Server, perm rbac.Requirement, atoms func() []ExportAtom) []coredx.Section {
	return diagnostics.Sections(perm, func(_ context.Context, v coredx.Viewer) (*diagnostics.Service, diagnostics.Narrowing, error) {
		s := get()
		if s == nil {
			return nil, diagnostics.Narrowing{}, errSectionsNoServer
		}
		var table []ExportAtom
		if atoms != nil {
			table = atoms()
		}
		n, err := s.diagnosticsNarrowing(v, table)
		if err != nil {
			return nil, diagnostics.Narrowing{}, err
		}
		return s.diagnosticsServiceOrNew(), n, nil
	})
}

// diagnosticsNarrowing is HEAD's export narrowing for the viewer v. A HEAD atom
// is held when v holds every core scope the table maps it to (an atom the table
// does not name, or names with no scope, is held by nobody), which is how
// HEAD's routes resolve an atom under core identity (stage 13's AllOf). The
// rows are narrowed by diagnosticsExportOptionsFor over that, and Requires is
// the core scopes of every narrowing atom v holds (exportNarrowedTo), which
// each section records for the download to check again: HEAD's NarrowedTo
// record, in core's scopes.
func (s *Server) diagnosticsNarrowing(v coredx.Viewer, table []ExportAtom) (diagnostics.Narrowing, error) {
	if len(table) == 0 {
		return diagnostics.Narrowing{}, errSectionsNoAtoms
	}
	scopes := make(map[auth.Permission][]rbac.Permission, len(table))
	for _, a := range table {
		scopes[a.Atom] = a.Scopes
	}
	holds := func(p auth.Permission) bool {
		sc := scopes[p]
		if len(sc) == 0 || v.Can == nil {
			return false
		}
		for _, x := range sc {
			if !v.Can(x) {
				return false
			}
		}
		return true
	}
	n := diagnostics.Narrowing{Options: s.diagnosticsExportOptionsFor(holds)}
	if !holds(auth.PermUsersManage) {
		var err error
		if n.Options.Hidden, err = s.booksHiddenFromExports(); err != nil {
			return diagnostics.Narrowing{}, err
		}
	}
	seen := map[rbac.Permission]bool{}
	for _, a := range s.exportNarrowedTo(holds) {
		for _, sc := range scopes[auth.Permission(a)] {
			if !seen[sc] {
				seen[sc] = true
				n.Requires = append(n.Requires, sc)
			}
		}
	}
	return n, nil
}

// booksHiddenFromExports is what a bundle for anyone but the library owner
// leaves out. It is judged for a user nothing was shared with: the bundle may be
// downloaded by another account that holds the same permissions.
func (s *Server) booksHiddenFromExports() (*diagnostics.HiddenBooks, error) {
	ctx := audience.WithResolver(context.Background(), func() audience.Audience { return audience.Clean })
	hidden, err := audiobooks.HiddenFrom(ctx, s.storeForWiring())
	if err != nil {
		return nil, err
	}
	ex, err := audiobooks.ExcludedFrom(s.storeForWiring(), audience.Clean)
	if err != nil {
		return nil, err
	}
	return &diagnostics.HiddenBooks{Has: hidden.Has, ByAuthor: ex.CountedByAuthor(), BySeries: ex.CountedBySeries()}, nil
}
