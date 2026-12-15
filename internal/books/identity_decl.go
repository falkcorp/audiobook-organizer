// file: internal/books/identity_decl.go
// guid: 9d2e5b84-7a13-4c60-8f9e-31b6c7a0d452

package books

import (
	"fmt"
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/books/keyscope"
	"github.com/falkcorp/mediacore/rbac"
)

// identityDecl is the input of books' key-scope rule: the catalog the kernel
// builds for the boot (core's scopes and books', earlyCatalog), the atom table
// and the ambient list (05-rbac §6.3). It is built and checked once, in
// Options, so a declaration core would refuse stops the boot before anything
// opens.
type identityDecl struct {
	catalog *rbac.Catalog
	atoms   []keyscope.AtomRow
	ambient []rbac.Permission
}

// ambientScopes is the ambient scope list: written into every imported key and
// custom role that is not Confined (05-rbac §6.3).
func ambientScopes() []rbac.Permission {
	return []rbac.Permission{"core:self", "core:metrics.read", scopeReading}
}

// keyScoper is books' key-scope rule over this declaration: the rule M3 used
// to import HEAD's keys, which books' key route keeps applying (F4-08 B10z).
func (d *identityDecl) keyScoper() (*keyscope.KeyScoper, error) {
	return keyscope.NewKeyScoper(d.atoms, d.catalog, d.ambient)
}

// buildIdentityDecl assembles the declaration.
func buildIdentityDecl() (*identityDecl, error) {
	cat, err := rbac.NewCatalog(append(rbac.CoreScopes(), booksPermissions()...)...)
	if err != nil {
		return nil, fmt.Errorf("books: core's scopes and books' do not make a catalog: %w", err)
	}
	atoms := make([]keyscope.AtomRow, 0, len(AtomTable()))
	for _, a := range AtomTable() {
		atoms = append(atoms, keyscope.AtomRow{Name: a.Name, Scopes: slices.Clone(a.Scopes)})
	}
	return &identityDecl{catalog: cat, atoms: atoms, ambient: ambientScopes()}, nil
}
