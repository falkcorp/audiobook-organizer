// file: internal/server/mcp_importer.go
// guid: 6df2ab50-5850-40bb-ae80-8100826cb51d

package server

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/importer"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/audiobook-organizer/internal/server/mcp"
)

// mcpImporter is the AI import tools' way to the folder import of the web app.
// It starts no scan and no library-wide import.
type mcpImporter struct {
	s         *Server
	folders   *handlers.ImportFolderHandler
	organizes func() bool
}

func (m *mcpImporter) Waiting(ctx context.Context, after string, limit int) ([]mcp.Waiting, string, error) {
	st := m.s.storeForWiring()
	db, ok := st.(database.ScanPendingStore)
	if !ok {
		return nil, "", nil
	}
	hidden, err := m.s.hiddenBookNames(ctx)
	if err != nil {
		return nil, "", err
	}
	rows, err := db.ListScanPending(ctx, "", after, limit+1)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[limit-1].ID
	}
	var out []mcp.Waiting
	for _, r := range rows {
		title, author := scanner.PendingFolderGuess(r.Folder, r.Root)
		if hidden.Mentions(r.Folder, title, r.LastError) {
			continue
		}
		if b, err := st.GetBookByFilePath(r.Folder); err != nil {
			return nil, "", err
		} else if b != nil {
			continue
		}
		out = append(out, mcp.Waiting{ID: r.ID, Folder: under(r.Root, r.Folder), Title: title, Author: author, State: r.State,
			Problem: strings.ReplaceAll(r.LastError, r.Root+string(filepath.Separator), ""), Files: r.FileCount, Bytes: r.TotalBytes, Since: r.FirstSeen})
	}
	return out, next, nil
}

func (m *mcpImporter) Find(ctx context.Context, ref string) (string, error) {
	path := ref
	if !filepath.IsAbs(ref) {
		path = ""
		if db, ok := m.s.storeForWiring().(database.ScanPendingStore); ok {
			row, err := db.GetScanPending(ctx, ref)
			if err != nil {
				return "", err
			}
			if row != nil {
				path = row.Folder
			}
		}
	}
	if path == "" {
		// A path below an import folder, as Waiting shows it.
		list, err := roots.Installed().List(ctx)
		if err != nil {
			return "", err
		}
		for _, r := range list {
			p := filepath.Join(r.Path, ref)
			if _, info, err := roots.Installed().StatAllowed(p); err == nil && info.IsDir() {
				path = p
				break
			}
		}
	}
	if path == "" {
		return "", nil
	}
	hidden, err := m.s.hiddenBookNames(ctx)
	if err != nil || hidden.Mentions(path) {
		return "", err
	}
	return path, nil
}

func (m *mcpImporter) Shown(ctx context.Context, path string) string {
	list, err := roots.Installed().List(ctx)
	if err != nil {
		return filepath.Base(path)
	}
	for _, r := range list {
		root := r.Path
		if real, err := filepath.EvalSymlinks(root); err == nil {
			root = real
		}
		if rel := under(root, path); rel != path {
			return rel
		}
	}
	return filepath.Base(path)
}

// under is path below root, or path when it is not.
func under(root, path string) string {
	if rel, ok := strings.CutPrefix(path, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator)); ok {
		return rel
	}
	return path
}

func (m *mcpImporter) Plan(ctx context.Context, path string) (*importer.FolderPlan, error) {
	return m.s.importService.PlanFolder(ctx, path)
}

func (m *mcpImporter) Import(ctx context.Context, can func(auth.Permission) bool, req *importer.ImportFolderRequest) (*importer.ImportFolderResponse, error) {
	return m.folders.Import(ctx, can, req)
}

func (m *mcpImporter) Organizes() bool { return m.organizes != nil && m.organizes() }

func (m *mcpImporter) Run(ctx context.Context, fn func(context.Context)) bool {
	// Once the server is stopping, bgWG may already be in Wait.
	if m.s.bgCtx.Err() != nil {
		return false
	}
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	unhook := context.AfterFunc(m.s.bgCtx, cancel)
	m.s.bgWG.Go("mcp-import", func() {
		defer cancel()
		defer unhook()
		fn(run)
	})
	return true
}
