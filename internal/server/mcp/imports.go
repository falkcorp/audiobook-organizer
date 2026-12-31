// file: internal/server/mcp/imports.go
// guid: 1af57e5d-d9a7-4ab0-a8ab-64867baeecf7

package mcp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	"github.com/falkcorp/audiobook-organizer/internal/importer"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

const (
	maxFolderPreviews = 20 // kept per person
	previewsPerMin    = 20
	maxShownFiles     = 50
	maxKeptImports    = 20 // finished ones, per person
)

// importWait is how long import_book holds a call: an app gives up on one that
// takes a minute. The import goes on without it.
var importWait = 45 * time.Second

// Waiting is a folder the scan found and has not read in yet.
type Waiting struct {
	ID, Folder, Title, Author, State, Problem string
	Files                                     int
	Bytes                                     int64
	Since                                     time.Time
}

// Importer brings folders in.
type Importer interface {
	// Waiting lists folders that wait to be read in, without those that hold a
	// book already or name something hidden from ctx's caller. next is "" at the end.
	Waiting(ctx context.Context, after string, limit int) (rows []Waiting, next string, err error)
	// Find is the path of the folder a caller names, by the id of a waiting
	// one or by path; "" when it names something hidden from them.
	Find(ctx context.Context, ref string) (string, error)
	// Shown is path without the folders above the one it was found in.
	Shown(ctx context.Context, path string) string
	Plan(ctx context.Context, path string) (*importer.FolderPlan, error)
	Import(ctx context.Context, can func(auth.Permission) bool, req *importer.ImportFolderRequest) (*importer.ImportFolderResponse, error)
	// Organizes is whether imported files are moved when the request says nothing.
	Organizes() bool
	// Run calls fn apart from the request ctx belongs to, until the server
	// stops. False: the server is stopping and fn is not called.
	Run(ctx context.Context, fn func(context.Context)) bool
}

var importPerms = []auth.Permission{auth.PermScanTrigger, auth.PermLibraryView}

type importableIn struct {
	Limit  int    `json:"limit,omitempty" jsonschema:"folders per page, 1 to 100; 20 when absent"`
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor of the last answer"`
}

type importable struct {
	ID      string    `json:"id"`
	Folder  string    `json:"folder"`
	Title   string    `json:"title,omitempty" jsonschema:"a guess from the folder's name"`
	Author  string    `json:"author,omitempty" jsonschema:"a guess from the folder's name"`
	Files   int       `json:"files"`
	MB      float64   `json:"megabytes"`
	Since   time.Time `json:"found_at"`
	State   string    `json:"state" jsonschema:"pending waits its turn, processing is being read in now, failed was tried"`
	Problem string    `json:"problem,omitempty" jsonschema:"why it is not in yet"`
}

type importableOut struct {
	Folders []importable `json:"folders"`
	Next    string       `json:"next_cursor,omitempty" jsonschema:"absent on the last page; a page can be short"`
}

func listImportable() Tool {
	return define(Tool{
		Name: "list_importable", Title: "Folders waiting to be imported", Group: GroupImports, Needs: importPerms, Own: true, ReadOnly: true,
		Description: "List folders with new audio that the server found and has not read in yet. It reads them in by itself, in turn; use preview_import and import_book for one the person wants now.",
	}, func(c *Call, in importableIn) (importableOut, error) {
		out := importableOut{Folders: []importable{}}
		limit := in.Limit
		if limit <= 0 {
			limit = defaultPage
		}
		rows, next, err := c.Importer.Waiting(c.Ctx, in.Cursor, min(limit, maxPage))
		if err != nil {
			return out, err
		}
		for _, r := range rows {
			out.Folders = append(out.Folders, importable{ID: r.ID, Folder: r.Folder, Title: r.Title, Author: r.Author,
				Files: r.Files, MB: megabytes(r.Bytes), Since: r.Since, State: r.State, Problem: r.Problem})
		}
		out.Next = next
		return out, nil
	})
}

func megabytes(n int64) float64 { return float64(n*10/(1<<20)) / 10 }

type previewImportIn struct {
	Folder string `json:"folder" jsonschema:"the id of a folder from list_importable, or the path of a folder that directly holds one book's audio files"`
}

// plannedImport is a previewed folder, with the name the person was shown.
type plannedImport struct {
	importer.FolderPlan
	shown string
}

type importPreview struct {
	PreviewID string    `json:"preview_id"`
	Until     time.Time `json:"valid_until"`
	Folder    string    `json:"folder"`
	Title     string    `json:"title"`
	Author    string    `json:"author,omitempty"`
	Series    string    `json:"series,omitempty"`
	Number    int       `json:"number_in_series,omitempty"`
	Narrator  string    `json:"narrator,omitempty"`
	Files     int       `json:"files"`
	Names     []string  `json:"file_names" jsonschema:"in chapter order, the first 50"`
	MB        float64   `json:"megabytes"`
	Moves     bool      `json:"moves_files" jsonschema:"whether the server moves the files into its library folder when import_book does not say"`
	Similar   []book    `json:"similar_books,omitempty" jsonschema:"books already in the library with this title: ask the person before importing another copy"`
}

func previewImport() Tool {
	return define(Tool{
		Name: "preview_import", Title: "Preview an import", Group: GroupImports, Needs: importPerms, Own: true, ReadOnly: true,
		Description: "Show the one book a folder would become. Changes nothing: import_book does, with the preview_id, within 10 minutes.",
	}, func(c *Call, in previewImportIn) (importPreview, error) {
		if !c.looks.take(c.UserID) {
			return importPreview{}, refuse("That is a lot of previews. Wait a minute.")
		}
		ref := strings.TrimSpace(in.Folder)
		if ref == "" {
			return importPreview{}, refuse("Give the folder's id or path.")
		}
		path, err := c.Importer.Find(c.Ctx, ref)
		if err != nil {
			return importPreview{}, err
		}
		if path == "" {
			return importPreview{}, refuse(noFolder)
		}
		plan, err := c.Importer.Plan(c.Ctx, path)
		if err != nil {
			return importPreview{}, c.importRefusal(err)
		}
		out := importPreview{Folder: c.Importer.Shown(c.Ctx, plan.Folder), Title: plan.Title, Author: plan.Author, Series: plan.Series,
			Number: plan.SeriesNumber, Narrator: plan.Narrator, Files: len(plan.Files), Names: plan.Files[:min(len(plan.Files), maxShownFiles)],
			MB: megabytes(plan.Bytes), Moves: c.Importer.Organizes()}
		if plan.Title != "" {
			p, _, err := c.list(maxMatches, 0, "", audiobooks.ListFilters{FieldFilters: bookFilter{Title: plan.Title}.textFields()})
			if err != nil {
				return importPreview{}, err
			}
			if out.Similar, err = c.rows(p.shown); err != nil {
				return importPreview{}, err
			}
		}
		out.PreviewID, out.Until = c.folders.put(c.UserID, plannedImport{FolderPlan: *plan, shown: out.Folder})
		return out, nil
	})
}

const noFolder = "There is no folder there that can be imported."

// importRefusal is err as the caller may read it. The importer's own texts name
// full paths and the ids of books that can be hidden from them.
func (c *Call) importRefusal(err error) error {
	switch {
	case errors.Is(err, roots.ErrPathNotAllowed), errors.Is(err, fs.ErrNotExist), errors.Is(err, importer.ErrFolderNotDirectory):
		return refuse(noFolder)
	case errors.Is(err, importer.ErrFolderNoAudio):
		return refuse("The folder holds no audio files.")
	case errors.Is(err, importer.ErrFolderNestedAudio):
		return refuse("The folder has folders with audio in it. Name the one that directly holds one book's files.")
	case errors.Is(err, importer.ErrFolderBadLink):
		return refuse("The folder holds a link instead of a real audio file, which is not imported.")
	case errors.Is(err, importer.ErrFolderTooManyFiles):
		return refuse("The folder holds more files than one book may have.")
	case errors.Is(err, importer.ErrFolderChanged):
		return refuse("The files in the folder changed since the preview. Preview it again.")
	}
	if held, ok := errors.AsType[*importer.FolderHeldError](err); ok {
		switch held.Reason {
		case scanner.FolderHoldRecentlyWritten:
			return refuse("The folder was written to a few minutes ago and may still be downloading. Try again later.")
		case scanner.FolderHoldMissingAudio:
			return refuse("A file in the folder has a blank stretch where part of the audio never arrived. It needs a new download.")
		}
		return refuse("The folder is still downloading. Try again when that has finished.")
	}
	if bad, ok := errors.AsType[*importer.FolderUnreadableError](err); ok {
		return refuse(fmt.Sprintf("%d file(s) in the folder cannot be read and may be damaged: %s.", bad.Count, strings.Join(bad.Files, "; ")))
	}
	if part, ok := errors.AsType[*importer.FolderImportIncompleteError](err); ok {
		mcpLog.Error("import left book %s without all of its files: %v", part.BookID, err)
		return refuse(fmt.Sprintf("The book was made (id %s) but not all of its files could be added. The person should look at it in the web app.", part.BookID))
	}
	if claimed, ok := errors.AsType[*importer.FolderAlreadyImportedError](err); ok {
		var named []string
		for _, o := range claimed.Owners {
			b, err := c.Store.GetBookByID(o.BookID)
			if err != nil {
				return err
			}
			if b == nil || !audience.FromContext(c.Ctx).Allows(b) {
				continue
			}
			where := ""
			if !live(b) {
				where = ", which is in the trash or set aside"
			}
			named = append(named, fmt.Sprintf("%q (%s)%s", b.Title, b.ID, where))
		}
		if len(named) == 0 {
			return refuse(noFolder)
		}
		return refuse("The folder is already in the library: " + strings.Join(named, ", ") + ".")
	}
	return err
}

type importBookIn struct {
	PreviewID string `json:"preview_id"`
	Organize  *bool  `json:"organize,omitempty" jsonschema:"move the files into the library folder; leave out to do what the server is set to"`
}

type importRun struct {
	JobID    string    `json:"job_id"`
	State    string    `json:"state" jsonschema:"importing, done or failed"`
	Folder   string    `json:"folder"`
	Started  time.Time `json:"started_at"`
	BookID   string    `json:"book_id,omitempty"`
	Title    string    `json:"title,omitempty"`
	Files    int       `json:"files,omitempty"`
	Organize string    `json:"files_moved,omitempty" jsonschema:"what happens to the files: queued to move, or why they stay"`
	Problem  string    `json:"problem,omitempty"`
}

func importBook() Tool {
	return define(Tool{
		Name: "import_book", Title: "Import a previewed folder", Group: GroupImports, Needs: importPerms, Own: true, Idempotent: true,
		Description: "Make the previewed folder a book everyone sees. A large one takes minutes: when the state is importing, ask job_status later. Calling again with the same preview_id never makes a second book.",
	}, func(c *Call, in importBookIn) (importRun, error) {
		if in.Organize != nil && *in.Organize && !c.Can(auth.PermLibraryOrganize) {
			return importRun{}, refuse("Moving files needs the permission " + string(auth.PermLibraryOrganize) + ". Leave organize out, or set it to false.")
		}
		run, fresh, err := c.imports.begin(c.UserID, in.PreviewID, func() (plannedImport, bool) { return c.folders.get(c.UserID, in.PreviewID, true) })
		if err != nil {
			return importRun{}, err
		}
		if fresh {
			if !c.Importer.Run(c.Ctx, func(ctx context.Context) { c.runImport(ctx, run, in.Organize) }) {
				run.finish(importRun{State: "failed", Problem: "The server is restarting. Preview the folder again in a minute."})
			}
		}
		timer := time.NewTimer(importWait)
		defer timer.Stop()
		select {
		case <-run.done:
		case <-timer.C:
		case <-c.Ctx.Done():
		}
		out := run.now()
		if out.State == "failed" {
			return importRun{}, refuse(out.Problem)
		}
		return out, nil
	})
}

// runImport does run's import. ctx outlives the call.
func (c *Call) runImport(ctx context.Context, run *running, organize *bool) {
	own := *c
	own.Ctx = ctx
	end := importRun{State: "failed", Problem: "The server could not import it. The reason is in the server's log."}
	defer func() {
		if p := recover(); p != nil {
			mcpLog.Error("import panicked: %v\n%s", p, debug.Stack())
		}
		run.finish(end)
	}()
	res, err := c.Importer.Import(ctx, c.Can, &importer.ImportFolderRequest{FolderPath: run.plan.Folder, Organize: organize, Expect: run.plan.Print})
	if err != nil {
		if r, ok := errors.AsType[*refusal](own.importRefusal(err)); ok {
			end.Problem = r.msg
		} else if ctx.Err() != nil {
			end.Problem = "The server stopped before it was imported. Preview the folder again."
		} else {
			mcpLog.Error("import failed: %v", err)
		}
		return
	}
	mcpLog.Info("book %s imported by user %s via %s", res.ID, c.UserID, c.Via)
	end = importRun{State: "done", BookID: res.ID, Title: res.Title, Files: res.FileCount}
	switch {
	case res.OrganizeOperationID != "":
		end.Organize = "queued to move into the library folder"
	case res.OrganizeSkipped != "":
		end.Organize = "they stay where they are: " + res.OrganizeSkipped
	default:
		end.Organize = "they stay where they are"
	}
}

type jobStatusIn struct {
	JobID string `json:"job_id,omitempty" jsonschema:"one import; absent lists all of the person's recent ones"`
}

type jobStatusOut struct {
	Jobs []importRun `json:"jobs" jsonschema:"newest first"`
}

func jobStatus() Tool {
	return define(Tool{
		Name: "job_status", Title: "How imports are going", Group: GroupImports, Needs: importPerms, Own: true, ReadOnly: true,
		Description: "Show the imports this person started with import_book. The list is forgotten when the server restarts.",
	}, func(c *Call, in jobStatusIn) (jobStatusOut, error) {
		out := jobStatusOut{Jobs: []importRun{}}
		for _, r := range c.imports.of(c.UserID) {
			if in.JobID == "" || r.id == in.JobID {
				out.Jobs = append(out.Jobs, r.now())
			}
		}
		if in.JobID != "" && len(out.Jobs) == 0 {
			return out, refuse("There is no import with that id. Look for the book with find_books.")
		}
		return out, nil
	})
}

// running is one import. Its id is the preview's, so asking twice finds the
// first.
type running struct {
	id, user string
	plan     plannedImport
	done     chan struct{}

	mu   sync.Mutex
	show importRun
}

func (r *running) now() importRun {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.show
}

func (r *running) finish(end importRun) {
	r.mu.Lock()
	end.JobID, end.Folder, end.Started = r.show.JobID, r.show.Folder, r.show.Started
	r.show = end
	r.mu.Unlock()
	close(r.done)
}

// imports are the imports started since the server did.
type imports struct {
	mu  sync.Mutex
	all []*running // oldest first
}

// begin finds user's import id, or starts one of the plan take gives. A person
// has one import running at a time: each reads a whole book's files.
func (s *imports) begin(user, id string, take func() (plannedImport, bool)) (run *running, fresh bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ended := 0
	for _, r := range s.all {
		if r.user != user {
			continue
		}
		if r.id == id {
			return r, false, nil
		}
		select {
		case <-r.done:
			ended++
		default:
			return nil, false, refuse("Another import of this person is still running. Ask job_status, then try again: the preview is still good.")
		}
	}
	plan, ok := take()
	if !ok {
		return nil, false, refuse("That preview is not there any more. Preview the folder again.")
	}
	if ended >= maxKeptImports {
		i := slices.IndexFunc(s.all, func(r *running) bool { return r.user == user })
		s.all = slices.Delete(s.all, i, i+1)
	}
	run = &running{id: id, user: user, plan: plan, done: make(chan struct{}),
		show: importRun{JobID: id, State: "importing", Folder: plan.shown, Started: time.Now()}}
	s.all = append(s.all, run)
	return run, true, nil
}

func (s *imports) of(user string) (out []*running) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range slices.Backward(s.all) {
		if r.user == user {
			out = append(out, r)
		}
	}
	return out
}
