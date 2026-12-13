// file: core/internal/libraryhttp/browse.go
// guid: 969840c6-2d7a-4a37-85c0-43a9e1298b2f

package libraryhttp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/mediacore/library"
)

// maxEntries caps one listing; a longer directory answers truncated: true. A
// truncated listing is the first maxEntries directories in the disk's own order,
// sorted by name: the read stops once one more than the cap has been kept, so
// the cost of a request is bounded whatever the size of the directory, and the
// entries after the cap are not the alphabetically later ones.
const maxEntries = 5000

// maxExamined caps how many directory entries one listing LOOKS at, kept or not.
// maxEntries bounds what is returned; without this a directory of millions of
// plain files, none of them a directory, would be read to the end for a listing
// that keeps nothing. Reaching it also answers truncated: true.
const maxExamined = 100_000

// dirReadChunk is how many entries one ReadDir call reads, so a directory of
// millions of entries streams instead of being held whole.
const dirReadChunk = 256

// probeConcurrency bounds the Lstat calls that decorate a listing (a file's
// size and time, a directory's exclusion markers). A listing holds at most
// maxEntries entries and each probe is a filesystem round trip that may be a
// network one, so the fan-out is small and fixed: parallel enough to hide the
// latency of a share, too small to hammer it. It matches books'
// roots.ExcludedAmong.
const probeConcurrency = 8

// registryCaller filters the registry for the roots listing: core sees every
// registered root. It is the registry's reading right, never a filesystem
// view: a request-driven read of a directory goes through Root.GuardedFS,
// the read-only view that hides the root's AppDir and Quarantine area and
// examines the opened descriptor, because the route's caller is a person and
// not core, and core's own unguarded view is for core's own code.
const registryCaller = library.CoreOwner

// rootInfo is one entry of the roots listing.
type rootInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
	Path string `json:"path"` // "<root id>:", the root directory as a path
}

type rootsResponse struct {
	Roots []rootInfo `json:"roots"`
}

// pathRef names a directory: a root and a root-relative path ("" is the root).
type pathRef struct {
	Root string `json:"root"`
	Rel  string `json:"rel"`
}

// dirEntry is one listed entry: a directory, or with files=true a regular
// file. A file carries its size and modification time (Unix seconds); a
// directory carries excluded when it holds one of the declared exclusion
// markers.
type dirEntry struct {
	Name     string `json:"name"`
	Rel      string `json:"rel"`
	IsDir    bool   `json:"is_dir"`
	Size     *int64 `json:"size,omitempty"`
	ModTime  int64  `json:"mod_time,omitempty"`
	Excluded bool   `json:"excluded,omitempty"`
}

// diskInfo is the root's capacity and access, the picker's disk chips. The
// listing was read, so the root is readable; it is writable unless it is an
// external root, which nobody writes. TotalBytes and FreeBytes are the root's
// free-space reading (Root.Usage: FreeBytes is the space available to an
// unprivileged writer) and are left out when it cannot be read.
type diskInfo struct {
	Readable   bool    `json:"readable"`
	Writable   bool    `json:"writable"`
	TotalBytes *uint64 `json:"total_bytes,omitempty"`
	FreeBytes  *uint64 `json:"free_bytes,omitempty"`
}

type listingResponse struct {
	Root      string     `json:"root"`
	Rel       string     `json:"rel"`
	Parent    *pathRef   `json:"parent"` // null for the root itself
	Entries   []dirEntry `json:"entries"`
	Truncated bool       `json:"truncated,omitempty"`
	Disk      *diskInfo  `json:"disk,omitempty"`
}

// browse answers GET /browse: the readable roots without a root parameter,
// otherwise the directories (and with files=true the files) directly under
// root/rel.
func (s *Server) browse(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	files := false
	if v := q.Get("files"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			s.write(w, r, problem{Status: http.StatusBadRequest, Code: "library.invalid_query", Detail: "files must be true or false"})
			return
		}
		files = b
	}
	rootParam := q.Get("root")
	if rootParam == "" {
		if q.Get("rel") != "" {
			s.write(w, r, problem{Status: http.StatusBadRequest, Code: "library.invalid_path", Detail: "rel needs root"})
			return
		}
		s.listRoots(w)
		return
	}
	rel := q.Get("rel")
	if rel != "" {
		if err := validWireRel(rel); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	root, err := s.lib.Root(library.RootID(rootParam))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if p := hiddenPath(root.Spec(), rel); p != nil {
		s.write(w, r, *p)
		return
	}
	// GuardedFS refuses a disabled root; reads are not gated on the mount, so an
	// unmounted share (which reads as an empty tree) is refused by Mounted first.
	if err := root.Mounted(r.Context()); err != nil {
		s.fail(w, r, err)
		return
	}
	fsys, err := root.GuardedFS()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if p := s.checkDirs(fsys, rel); p != nil {
		s.write(w, r, *p)
		return
	}
	dir := rel
	if dir == "" {
		dir = "."
	}
	f, err := fsys.Open(dir)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer s.closeLogged(f, rel)
	rd, ok := f.(fs.ReadDirFile)
	if !ok {
		s.fail(w, r, errors.New("libraryhttp: the root's files do not list"))
		return
	}
	entries, truncated, err := readDirs(r.Context(), rd, root.Spec(), rel, files, maxEntries, maxExamined)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	entries, err = s.decorate(r.Context(), fsys, entries)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.json(w, r, listingResponse{
		Root: rootParam, Rel: rel, Parent: parentOf(rootParam, rel), Entries: entries, Truncated: truncated,
		Disk: s.disk(r.Context(), root),
	})
}

// disk is the listed root's diskInfo. A failed capacity reading is logged and
// leaves the figures out: the listing itself was read, and a picker without
// disk chips is still a picker.
func (s *Server) disk(ctx context.Context, root *library.Root) *diskInfo {
	d := &diskInfo{Readable: true, Writable: root.Spec().Role != library.RoleExternal}
	u, err := root.Usage(ctx)
	if err != nil {
		s.log.Warn("libraryhttp: could not read a root's capacity", "root", string(root.ID()), "err", oneLine(err.Error()))
		return d
	}
	d.TotalBytes, d.FreeBytes = &u.Total, &u.Avail
	return d
}

// decorate fills what the directory read does not carry: a file's size and
// modification time, and whether a directory holds an exclusion marker. Each is
// one Lstat through the guarded view (never following a link), run on a
// bounded pool (probeConcurrency) where each probe writes only its own entry. A
// file that vanished between the read and its Lstat is dropped. Any other probe
// error fails the listing: a directory whose marker cannot be checked must not
// be shown as included, which is books' own rule (roots.Excluded). The first
// error stops further probes from starting.
func (s *Server) decorate(ctx context.Context, fsys library.RootReader, entries []dirEntry) ([]dirEntry, error) {
	if len(entries) == 0 {
		return entries, nil
	}
	gone := make([]bool, len(entries))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(probeConcurrency)
	for i := range entries {
		if !entries[i].IsDir || len(s.markers) > 0 {
			g.Go(func() error {
				if err := gctx.Err(); err != nil {
					return err
				}
				vanished, err := s.probe(fsys, &entries[i])
				gone[i] = vanished
				return err
			})
		}
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	out := entries[:0]
	for i, e := range entries {
		if !gone[i] {
			out = append(out, e)
		}
	}
	return out, nil
}

// probe decorates one entry; vanished reports a file that is no longer there
// (or is no longer a regular file).
func (s *Server) probe(fsys library.RootReader, e *dirEntry) (vanished bool, err error) {
	if !e.IsDir {
		fi, err := fsys.Lstat(e.Rel)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return true, nil
		case err != nil:
			return false, err
		case !fi.Mode().IsRegular():
			return true, nil
		}
		size := fi.Size()
		e.Size, e.ModTime = &size, fi.ModTime().Unix()
		return false, nil
	}
	for _, m := range s.markers {
		_, err := fsys.Lstat(e.Rel + "/" + m)
		switch {
		case err == nil:
			e.Excluded = true
			return false, nil
		case errors.Is(err, fs.ErrNotExist):
		default:
			return false, err
		}
	}
	return false, nil
}

// readDirs streams the directories directly under rel (the directory d lists),
// dirReadChunk entries at a time, keeping only what the picker shows: a real
// directory (a symlink is not one, whatever it points at), or with files a
// regular file (a symlink is not one either), not dot-prefixed, not the root's
// AppDir or Quarantine area. Its work is bounded twice, so a request
// costs the same whatever the directory holds: it stops as soon as one more than
// limit entries have been kept, and as soon as more than examineLimit entries
// have been looked at, kept or not, and either way reports truncated (the first
// entries in the disk's own order, not the alphabetically first). It looks at ctx
// between chunks, so a client that has gone stops the read. The kept entries
// are sorted by name.
func readDirs(ctx context.Context, d fs.ReadDirFile, spec library.RootSpec, rel string, files bool, limit, examineLimit int) (entries []dirEntry, truncated bool, err error) {
	entries = []dirEntry{}
	examined := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		ents, rerr := d.ReadDir(dirReadChunk)
		for _, e := range ents {
			if examined++; examined > examineLimit {
				sortEntries(entries)
				return entries, true, nil
			}
			name := e.Name()
			// DirEntry.Type comes from the directory read without following
			// links, so a symlink (to a directory or not) is neither IsDir nor
			// IsRegular.
			isDir := e.Type().IsDir()
			if (!isDir && !(files && e.Type().IsRegular())) || strings.HasPrefix(name, ".") {
				continue
			}
			erel := name
			if rel != "" {
				erel = rel + "/" + name
			}
			if isReserved(spec, erel) {
				continue
			}
			if len(entries) == limit {
				sortEntries(entries)
				return entries, true, nil
			}
			entries = append(entries, dirEntry{Name: name, Rel: erel, IsDir: isDir})
		}
		switch {
		case rerr == nil:
		case errors.Is(rerr, io.EOF):
			sortEntries(entries)
			return entries, false, nil
		default:
			return nil, false, rerr
		}
	}
}

func sortEntries(entries []dirEntry) {
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
}

func (s *Server) listRoots(w http.ResponseWriter) {
	// Readable with an Owner keeps the roots that owner may read; for core
	// that is every registered root.
	roots := s.lib.Roots(library.RootFilter{Owner: registryCaller, Readable: true})
	out := rootsResponse{Roots: make([]rootInfo, 0, len(roots))}
	for _, rt := range roots {
		sp := rt.Spec()
		name := sp.Name
		if name == "" {
			name = string(sp.ID)
		}
		out.Roots = append(out.Roots, rootInfo{ID: string(sp.ID), Name: name, Role: sp.Role.String(), Path: string(sp.ID) + ":"})
	}
	b, err := json.Marshal(out)
	if err != nil {
		s.log.Error("libraryhttp: encode roots", "err", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, werr := w.Write(append(b, '\n')); werr != nil {
		s.log.Warn("libraryhttp: write roots", "err", werr)
	}
}

// closeLogged closes the directory a request listed and logs a failure: the
// listing was already read, so a close error changes no answer, but it is
// evidence about the disk and must not vanish.
func (s *Server) closeLogged(c io.Closer, what string) {
	if err := c.Close(); err != nil {
		s.log.Warn("libraryhttp: could not close a directory", "dir", oneLine(what), "err", oneLine(err.Error()))
	}
}

// json writes v as the 200 body.
func (s *Server) json(w http.ResponseWriter, r *http.Request, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(append(b, '\n')); err != nil {
		s.log.Warn("libraryhttp: write response", "err", err)
	}
}

// validWireRel is library.ValidateRel plus the backslash: a Windows separator
// is a path the caller got wrong, never a directory name worth reaching.
func validWireRel(rel string) error {
	if strings.ContainsRune(rel, '\\') {
		return library.ErrBadRel
	}
	return library.ValidateRel(rel)
}

// parentOf is the directory above rel: nil for the root itself, the root for a
// top-level directory.
func parentOf(root, rel string) *pathRef {
	if rel == "" {
		return nil
	}
	return &pathRef{Root: root, Rel: library.Path{Root: library.RootID(root), Rel: rel}.Dir().Rel}
}

// hiddenPath is the refusal for a rel that is, or is under, a dot-prefixed
// directory or the root's AppDir or Quarantine area. It is purely syntactic,
// so the answer is the same whether or not the name exists.
func hiddenPath(spec library.RootSpec, rel string) *problem {
	if rel == "" {
		return nil
	}
	hidden := isReserved(spec, rel)
	for c := range strings.SplitSeq(rel, "/") {
		if strings.HasPrefix(c, ".") {
			hidden = true
		}
	}
	if !hidden {
		return nil
	}
	return &problem{Status: http.StatusForbidden, Code: "library.path_hidden", Detail: "this directory is not browsable"}
}

// isReserved reports whether rel is the root's AppDir or Quarantine area or
// under one. The match ignores case: a case-insensitive volume reaches the
// same directory by another spelling.
func isReserved(spec library.RootSpec, rel string) bool {
	for _, dir := range []string{spec.AppDir, spec.Quarantine} {
		if dir == "" {
			continue
		}
		if strings.EqualFold(rel, dir) {
			return true
		}
		if len(rel) > len(dir) && rel[len(dir)] == '/' && strings.EqualFold(rel[:len(dir)], dir) {
			return true
		}
	}
	return false
}

// checkDirs requires every component of rel to be a real directory: Lstat does
// not follow, so a symlink to a directory, on the way or at the end, is
// refused instead of followed.
func (s *Server) checkDirs(fsys library.RootReader, rel string) *problem {
	if rel == "" {
		return nil
	}
	parts := strings.Split(rel, "/")
	for i := range parts {
		fi, err := fsys.Lstat(strings.Join(parts[:i+1], "/"))
		if err != nil {
			p, ok := mapError(err)
			if !ok {
				s.log.Error("libraryhttp: lstat", "err", err)
				p = problem{Status: http.StatusInternalServerError, Code: "internal"}
			}
			return &p
		}
		if !fi.Mode().IsDir() {
			return &problem{Status: http.StatusBadRequest, Code: "library.not_a_directory", Detail: "not a directory"}
		}
	}
	return nil
}
