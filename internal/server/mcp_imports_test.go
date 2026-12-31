// file: internal/server/mcp_imports_test.go
// guid: 5d8cc0f4-1b02-4ea9-a26b-338c7aabf6e8

package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

func (f *mcpFixture) allowImports(t *testing.T, token string) {
	t.Helper()
	code, _ := f.access(t, token, http.MethodPut, "/api/v1/me/ai-access", `{"groups":{"imports":true}}`)
	require.Equal(t, http.StatusOK, code)
}

type mcpImport struct {
	Job      string `json:"job_id"`
	State    string
	Folder   string
	BookID   string `json:"book_id"`
	Title    string
	Files    int
	Moved    string `json:"files_moved"`
	Problem  string
	Preview  string                       `json:"preview_id"`
	Names    []string                     `json:"file_names"`
	Moves    bool                         `json:"moves_files"`
	Similars []struct{ ID, Title string } `json:"similar_books"`
}

// importFixture adds an import folder and returns it with a way to fill it.
func importFixture(t *testing.T) (f *mcpFixture, root string, folder func(name string, files ...string) string) {
	t.Helper()
	f = newMCPFixture(t)
	f.allowImports(t, f.member)
	ext, organize := config.Get().SupportedExtensions, config.Get().AutoOrganize
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions, c.AutoOrganize = []string{".mp3"}, false })
	t.Cleanup(func() {
		config.SetForTest(func(c *config.Config) { c.SupportedExtensions, c.AutoOrganize = ext, organize })
	})
	t.Cleanup(bookfileaudio.SetProbeForTesting(func(string) (*mediainfo.MediaInfo, error) { return &mediainfo.MediaInfo{Duration: 60}, nil }))
	scanner.SetStore(f.store)
	t.Cleanup(func() { scanner.SetStore(nil) })
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	roots.AddImportRootForTest(t, root, "new")
	return f, root, func(name string, files ...string) string {
		dir := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		for _, n := range files {
			require.NoError(t, os.WriteFile(filepath.Join(dir, n), []byte("audio "+name+n), 0o644))
		}
		return dir
	}
}

func (f *mcpFixture) booksHeld(t *testing.T) int {
	t.Helper()
	all, err := f.store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	return len(all)
}

func TestMCP_ImportAFolder(t *testing.T) {
	f, root, folder := importFixture(t)
	dir := folder("Ann Writer/Dune", "01.mp3", "02.mp3")
	require.NoError(t, f.store.UpsertScanPending(t.Context(), database.ScanPending{Folder: dir, Root: root, Files: []database.ScanPendingFile{
		{Path: filepath.Join(dir, "01.mp3"), Size: 1 << 20}, {Path: filepath.Join(dir, "02.mp3"), Size: 2 << 20}}}))
	had := f.booksHeld(t)

	list := toolAnswer[struct {
		Folders []struct {
			ID, Folder, Title, Author, State string
			Files                            int
			MB                               float64 `json:"megabytes"`
		}
	}](t, f, f.member, "list_importable", nil)
	i := -1
	for n, r := range list.Folders {
		require.NotContains(t, r.Folder, root)
		if r.Title == "Dune" {
			i = n
		}
	}
	require.GreaterOrEqual(t, i, 0, "%+v", list)
	row := list.Folders[i]
	require.Equal(t, []any{"Ann Writer/Dune", "Ann Writer", "pending", 2, 3.0}, []any{row.Folder, row.Author, row.State, row.Files, row.MB})

	// The id, the path and the path below the import folder name the same one.
	var p mcpImport
	for _, ref := range []string{dir, "Ann Writer/Dune", row.ID} {
		p = toolAnswer[mcpImport](t, f, f.member, "preview_import", map[string]any{"folder": ref})
		require.Equal(t, []any{"Ann Writer/Dune", "Dune", []string{"01.mp3", "02.mp3"}, false}, []any{p.Folder, p.Title, p.Names, p.Moves})
		require.Empty(t, p.Similars)
	}
	require.Equal(t, had, f.booksHeld(t), "a preview makes nothing")

	// A preview belongs to who made it.
	f.allowImports(t, f.admin)
	text, refused := f.tool(t, f.admin, "import_book", map[string]any{"preview_id": p.Preview})
	require.True(t, refused, text)

	var wg sync.WaitGroup
	got := make([]mcpImport, 3)
	for n := range got {
		wg.Go(func() {
			got[n] = toolAnswer[mcpImport](t, f, f.member, "import_book", map[string]any{"preview_id": p.Preview})
		})
	}
	wg.Wait()
	for _, r := range got {
		require.Equal(t, got[0], r)
	}
	require.Equal(t, []any{"done", "Dune", 2, "they stay where they are"}, []any{got[0].State, got[0].Title, got[0].Files, got[0].Moved})
	require.Equal(t, had+1, f.booksHeld(t), "three calls make one book")

	jobs := func(token string) []mcpImport {
		return toolAnswer[struct{ Jobs []mcpImport }](t, f, token, "job_status", nil).Jobs
	}
	require.Equal(t, got[:1], jobs(f.member))
	require.Empty(t, jobs(f.admin), "another person's import")
	text, refused = f.tool(t, f.admin, "job_status", map[string]any{"job_id": got[0].Job})
	require.True(t, refused, text)

	// It is in the library now: not offered, not imported again.
	text, _ = f.tool(t, f.member, "list_importable", nil)
	require.NotContains(t, text, "Dune")
	text, refused = f.tool(t, f.member, "preview_import", map[string]any{"folder": dir})
	require.True(t, refused)
	require.Contains(t, text, got[0].BookID)

	folder("other copy/Dune", "01.mp3", "02.mp3")
	p = toolAnswer[mcpImport](t, f, f.member, "preview_import", map[string]any{"folder": "other copy/Dune"})
	require.Len(t, p.Similars, 1, "the person is told of the copy they have")
}

func TestMCP_ImportRefusals(t *testing.T) {
	f, root, folder := importFixture(t)
	had := f.booksHeld(t)
	folder("nested/disc 1", "a.mp3")
	outside := t.TempDir()
	const none = "There is no folder there that can be imported."
	for ref, says := range map[string]string{"nested": "directly holds one book", "gone": none, "../": none,
		outside: none, filepath.Join(root, "gone"): none, "/etc": none, " ": "folder's id or path"} {
		text, refused := f.tool(t, f.member, "preview_import", map[string]any{"folder": ref})
		require.True(t, refused, ref)
		require.Contains(t, text, says, ref)
		require.NotContains(t, text, root, ref)
	}

	// A folder whose book is hidden from the caller looks like no folder.
	dir := folder("Quiet", "a.mp3")
	_, err := f.store.CreateBook(&database.Book{ID: "quiet", Title: "Something Else", FilePath: dir, HiddenFromOthers: true})
	require.NoError(t, err)
	text, refused := f.tool(t, f.member, "preview_import", map[string]any{"folder": dir})
	require.True(t, refused)
	require.Equal(t, none, text)

	dir = folder("Changing", "a.mp3")
	p := toolAnswer[mcpImport](t, f, f.member, "preview_import", map[string]any{"folder": dir})
	folder("Changing", "b.mp3")
	text, refused = f.tool(t, f.member, "import_book", map[string]any{"preview_id": p.Preview})
	require.True(t, refused)
	require.Contains(t, text, "Preview it again")
	require.Equal(t, had+1, f.booksHeld(t), "only the test's own book")

	// Moving files is its own permission.
	role, err := f.store.CreateRole(&database.Role{ID: "brings", Name: "brings", Permissions: []string{string(auth.PermLibraryView), string(auth.PermScanTrigger)}})
	require.NoError(t, err)
	brings := f.as(t, "brings", role.ID)
	text, refused = f.tool(t, brings, "preview_import", map[string]any{"folder": dir})
	require.True(t, refused, "imports are off until the person turns them on: %s", text)
	f.allowImports(t, brings)
	p = toolAnswer[mcpImport](t, f, brings, "preview_import", map[string]any{"folder": dir})
	text, refused = f.tool(t, brings, "import_book", map[string]any{"preview_id": p.Preview, "organize": true})
	require.True(t, refused)
	require.Contains(t, text, string(auth.PermLibraryOrganize))
	require.Equal(t, "done", toolAnswer[mcpImport](t, f, brings, "import_book", map[string]any{"preview_id": p.Preview}).State)
}

// An app that hangs up does not stop the import it asked for, and a second
// import of the same person waits for the first.
func TestMCP_ImportOutlivesTheCall(t *testing.T) {
	f, _, folder := importFixture(t)
	started, hold := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := sync.OnceFunc(func() { close(hold) })
	t.Cleanup(release)
	t.Cleanup(bookfileaudio.SetProbeForTesting(func(string) (*mediainfo.MediaInfo, error) {
		once.Do(func() { close(started) })
		<-hold
		return &mediainfo.MediaInfo{Duration: 60}, nil
	}))
	preview := func(name string) string {
		return toolAnswer[mcpImport](t, f, f.member, "preview_import", map[string]any{"folder": folder(name, "a.mp3")}).Preview
	}
	first, second := preview("Slow"), preview("Next")

	ctx, hangUp := context.WithCancel(t.Context())
	defer hangUp()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		f.callUntil(t, ctx, f.member, "import_book", map[string]any{"preview_id": first})
	}()
	<-started
	hangUp()
	<-ended

	job := func() mcpImport {
		return toolAnswer[struct{ Jobs []mcpImport }](t, f, f.member, "job_status", map[string]any{"job_id": first}).Jobs[0]
	}
	require.Equal(t, "importing", job().State)
	text, refused := f.tool(t, f.member, "import_book", map[string]any{"preview_id": second})
	require.True(t, refused)
	require.Contains(t, text, "still running")
	release()
	require.Eventually(t, func() bool { return job().State == "done" }, 20*time.Second, 50*time.Millisecond)
	require.Equal(t, "done", toolAnswer[mcpImport](t, f, f.member, "import_book", map[string]any{"preview_id": second}).State, "the refused preview was kept")
}
