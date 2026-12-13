// file: core/internal/libraryhttp/routes.go
// guid: 40eef632-2b59-493d-b892-c4c759f7412a

// Package libraryhttp is the native HTTP surface of core's library: one route,
// GET /api/core/v1/library/browse, a directory picker over the registered
// roots (05-library). It mirrors taskhttp: the routes are returned as data
// (Route) and the package is dark until the kernel's start rule mounts it:
// nothing imports it yet.
//
// Every handler checks its route's permission itself (rbac.OperatorRequirement,
// the seven core scopes of HEAD's settings.manage atom, which include
// core:library.browse, against the caller's Principal.Perms), so a Route
// mounted bare enforces what the table says. HEAD's picker
// (GET /api/v1/filesystem/browse) is behind that atom, so core:library.browse
// alone would be wider than HEAD's reach; the row is table 4 of
// docs/plans/platform-core/f7-09-integrations-per-kind-reach.md. A refusal here
// is the second of three 403 shapes the integration and library routes produce
// (see integrationhttp/kindreach.go): permission_denied with required_permission
// the first scope the caller lacks and Detail "this needs <requirement>".
//
// The route lists directories by default; with files=true it lists the
// regular files beside them as well, with their size and modification time
// (the file picker of an import, F7-09 ruling R33). It is the same route under
// the same requirement either way: the opt-in widens what one listing shows,
// never where the caller may look. Every filesystem access goes through the
// library's confined, guarded RootFS, never a host path. Dot-prefixed entries
// and each root's AppDir and Quarantine area are neither listed nor browsable.
// Symlinks are never followed: a symlink to a directory is not a directory
// here, and a symlink to a file is not a file, so neither is listed and a
// symlinked directory cannot be browsed through.
//
// A listing inside a root also carries the root's capacity (Root.Usage, the
// free-space reading transfers use) and, for each directory, whether it holds
// one of the exclusion markers the app declared (Deps.ExclusionMarkers): books
// declares its scanner's .jabexclude, and the picker marks such a folder as
// excluded and offers to include it again.
//
// Out of scope: the spec's "a path an admin is registering" case, browsing a
// host path that is not yet under any registered root, which needs a different
// permission and a host-path allow-list. This route only browses roots that
// are already registered.
package libraryhttp

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/rbac"
)

// BasePath is where the routes mount.
const BasePath = "/api/core/v1/library"

// Route is one native route. Path is relative to BasePath ("/browse"). Perm is
// the route floor; Handler checks it too.
type Route struct {
	Method  string
	Path    string
	Name    string // operationId, "<verb><Noun>"
	Summary string
	Perm    rbac.Requirement
	Handler http.Handler
}

// Pattern is the route as a ServeMux pattern under BasePath.
func (r Route) Pattern() string { return r.Method + " " + BasePath + r.Path }

// Deps are what the routes call. Library is required; New refuses it missing
// rather than serving a route that fails open.
type Deps struct {
	// Library is the registry the picker reads. library.Manager satisfies it.
	Library Library
	// Log receives internal errors; nil discards.
	Log *slog.Logger
	// ExclusionMarkers are file names whose presence in a directory marks it
	// excluded from the app's scans (app.Options.LibraryExclusionMarkers;
	// books declares ".jabexclude"). A listed directory that holds one is
	// reported excluded: true. Each must be a single path component. None
	// marks nothing.
	ExclusionMarkers []string
}

// errNoLibrary is what New returns for a missing Library.
var errNoLibrary = errors.New("libraryhttp: Deps.Library is required")

// errBadMarker is what New returns for an exclusion marker that is not a
// single file name.
var errBadMarker = errors.New("libraryhttp: an exclusion marker must be one file name")

// Server holds the routes' dependencies.
type Server struct {
	lib     Library
	log     *slog.Logger
	markers []string
	routes  []Route
}

// New validates d and builds the routes.
func New(d Deps) (*Server, error) {
	if d.Library == nil {
		return nil, errNoLibrary
	}
	for _, m := range d.ExclusionMarkers {
		if m == "" || m == "." || m == ".." || strings.ContainsAny(m, "/\\") {
			return nil, fmt.Errorf("%w: %q", errBadMarker, m)
		}
	}
	s := &Server{lib: d.Library, log: d.Log, markers: slices.Clone(d.ExclusionMarkers)}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	r := Route{
		Method: "GET", Path: "/browse", Name: "browseLibrary",
		Summary: "List the library roots, or the entries under one root path",
		Perm:    rbac.OperatorRequirement(),
	}
	r.Handler = s.guard(r, s.browse)
	s.routes = []Route{r}
	return s, nil
}

// Routes returns the route table, in table order.
func (s *Server) Routes() []Route { return append([]Route(nil), s.routes...) }

// Handler serves every route under BasePath on its own ServeMux, for tests and
// for a bare mount. A request must already carry the caller's principal
// (auth.WithPrincipal) and its checker (rbac.WithChecker, or the service's Bind,
// as auth's middleware binds both); without a principal every route answers 401,
// and without a checker every route answers 403.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, r := range s.routes {
		mux.Handle(r.Pattern(), r.Handler)
	}
	return mux
}

// guard is every route's front door: the caller's principal must exist and
// satisfy the route floor. h runs only after that.
func (s *Server) guard(rt Route, h func(http.ResponseWriter, *http.Request)) http.Handler {
	perm := rt.Perm
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := auth.PrincipalFrom(r.Context()); !ok {
			s.write(w, r, problem{Status: http.StatusUnauthorized, Code: "unauthenticated", Detail: "sign in to use the library API"})
			return
		}
		// The check is rbac.RequireRequirement over the checker bound into the
		// request's context (auth's middleware binds the principal's own), so a
		// refusal is audited as core.permission.deny and counted as stage 13's
		// is, and it names the first scope the caller lacks.
		if err := rbac.RequireRequirement(r.Context(), perm); err != nil {
			s.write(w, r, forbidden(perm, err))
			return
		}
		h(w, r)
	})
}
