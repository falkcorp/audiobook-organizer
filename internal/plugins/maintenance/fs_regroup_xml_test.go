// file: internal/plugins/maintenance/fs_regroup_xml_test.go
// guid: 2a7c5e91-8d34-4b6f-a012-9f3e7c1d56ab

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/operations/runcap"
	"github.com/falkcorp/audiobook-organizer/internal/regroup"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

// itoa is shared with regroup_shattered_ai_test.go.
func itoa(n int) string { return strconv.Itoa(n) }

// resultLog returns the last log line with the given prefix.
func resultLog(t *testing.T, logs []string, prefix string) string {
	t.Helper()
	for _, log := range slices.Backward(logs) {
		if strings.HasPrefix(log, prefix) {
			return log
		}
	}
	t.Fatalf("no %q line in logs: %v", prefix, logs)
	return ""
}

// fsQueue is an OpQueueReader returning fixed active operations.
type fsQueue struct {
	rows []database.OperationV2Row
	err  error
}

func (q fsQueue) ListActiveOperationsV2() ([]database.OperationV2Row, error) { return q.rows, q.err }

// fsGuardStore counts hard deletes and can fail path lookups. The op must
// never hard-delete a book; the store slice it uses has no book_file delete.
type fsGuardStore struct {
	pebbleAPI
	hardDeletes atomic.Int64
	lookupErr   error
	// atPathRowsErr, when set, is BookFilesAtPath's answer: the gap check reads
	// every row at the path (retired ones included) through it.
	atPathRowsErr error
	// atPathErr and atPathIDs, when set, replace LiveBookIDsAtPath's answer,
	// so the apply's book-folder re-check sees an error or a book the real
	// store would not report.
	atPathErr error
	atPathIDs []string
}

func (s *fsGuardStore) LiveBookIDsAtPath(p string) ([]string, error) {
	if s.atPathErr != nil {
		return nil, s.atPathErr
	}
	if s.atPathIDs != nil {
		return s.atPathIDs, nil
	}
	return s.pebbleAPI.LiveBookIDsAtPath(p)
}

func (s *fsGuardStore) DeleteBook(id string) error {
	s.hardDeletes.Add(1)
	return s.pebbleAPI.DeleteBook(id)
}

func (s *fsGuardStore) BookFilesAtPath(p string) ([]database.BookFile, error) {
	if s.atPathRowsErr != nil {
		return nil, s.atPathRowsErr
	}
	if s.lookupErr != nil {
		return nil, s.lookupErr
	}
	return s.pebbleAPI.BookFilesAtPath(p)
}

func (s *fsGuardStore) GetBookFileByPath(p string) (*database.BookFile, error) {
	if s.lookupErr != nil {
		return nil, s.lookupErr
	}
	return s.pebbleAPI.GetBookFileByPath(p)
}

func fsSeedBook(t *testing.T, s *database.PebbleStore, title, path string) string {
	t.Helper()
	b, err := s.CreateBook(&database.Book{Title: title, FilePath: path})
	if err != nil || b == nil {
		t.Fatalf("CreateBook(%q): %v", path, err)
	}
	return b.ID
}

func fsSeedRow(t *testing.T, s *database.PebbleStore, bookID, path string) {
	t.Helper()
	if err := s.CreateBookFile(&database.BookFile{BookID: bookID, FilePath: path}); err != nil {
		t.Fatalf("CreateBookFile(%s, %q): %v", bookID, path, err)
	}
}

func fsRowCount(t *testing.T, s *database.PebbleStore) int {
	t.Helper()
	cores, err := s.GetAllBookFilesCore()
	if err != nil {
		t.Fatalf("GetAllBookFilesCore: %v", err)
	}
	return len(cores)
}

func fsPlan(t *testing.T, s regroupSnapshotReader) *fsRepairPlan {
	t.Helper()
	rep := &fakeReporter{}
	plan, err := planFSRepair(context.Background(), s, rep, t6g4RunEachHEAD(rep))
	if err != nil {
		t.Fatalf("planFSRepair: %v", err)
	}
	return plan
}

func fsGroupsOf(plan *fsRepairPlan, cat string) []fsRepairGroup {
	var out []fsRepairGroup
	for _, g := range plan.Groups {
		if g.Category == cat {
			out = append(out, g)
		}
	}
	return out
}

func fsLedgerTypes(t *testing.T, s *database.PebbleStore, opID string) map[string]int {
	t.Helper()
	changes, err := s.GetOperationChanges(opID)
	if err != nil {
		t.Fatalf("GetOperationChanges: %v", err)
	}
	out := map[string]int{}
	for _, c := range changes {
		if _, classified := database.ClassifyChangeType(c.ChangeType); !classified {
			t.Errorf("ledger row %s landed under a change type nobody classified", c.ChangeType)
		}
		out[c.ChangeType]++
	}
	return out
}

func fsSoftDeleted(t *testing.T, s *database.PebbleStore, id string) bool {
	t.Helper()
	b, err := s.GetBookByID(id)
	if err != nil || b == nil {
		t.Fatalf("book %s is gone (err=%v) — the op must never hard-delete", id, err)
	}
	return b.IsSoftDeleted()
}

// seedFragments seeds n chapter-fragment books under base; the first one owns
// a book_file row at its path, the rest own none (both shapes are in prod).
func seedFragments(t *testing.T, s *database.PebbleStore, base, prefix string, n int) []string {
	t.Helper()
	var ids []string
	for i := 1; i <= n; i++ {
		p := fmt.Sprintf("%s/%s - %d/%d.mp3", base, prefix, i, n)
		if !fsRegroupProtectedPath(p) { // never write into a protected tree, even a fake one
			fsWriteFile(t, p)
		}
		id := fsSeedBook(t, s, "", p)
		if i == 1 {
			fsSeedRow(t, s, id, p)
		}
		ids = append(ids, id)
	}
	return ids
}

// fsFragBases gives each test (and subtest) its own real book folder, so the
// chapter files the op stats before creating a row exist on disk.
var fsFragBases sync.Map // *testing.T -> string

func fsFragBase(t *testing.T) string {
	t.Helper()
	if v, ok := fsFragBases.Load(t); ok {
		return v.(string)
	}
	base := filepath.Join(t.TempDir(), "Bruce Wayne", "Knightfall - Knightfall")
	fsFragBases.Store(t, base)
	t.Cleanup(func() { fsFragBases.Delete(t) })
	return base
}

// fsWriteFile creates a stand-in audio file at p.
func fsWriteFile(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fsForce relabels every group, to drive the apply's own re-checks on a group
// the planner already refused.
func fsForce(plan *fsRepairPlan, cat string) {
	for i := range plan.Groups {
		plan.Groups[i].Category = cat
	}
}

func fsPrimary(t *testing.T, s *database.PebbleStore, id string) bool {
	t.Helper()
	b, err := s.GetBookByID(id)
	if err != nil || b == nil {
		t.Fatalf("book %s is gone (err=%v)", id, err)
	}
	return b.IsPrimaryVersion == nil || *b.IsPrimaryVersion
}

// Category 1, dry run: the default run reports the group and its plan line
// and writes nothing.
func TestFsRegroupFragments_DryRunReportsPlanAndWritesNothing(t *testing.T) {
	s := regroupStore(t)
	ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	before := fsRowCount(t, s)

	p := &Plugin{deps: &fakeDeps{store: s}}
	rep := &opIDReporter{id: "op-dry"}
	if err := p.runFSRegroupXML(context.Background(), nil, rep); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	sum := resultLog(t, rep.logs, "DRY RUN PLAN:")
	if !strings.Contains(sum, "fragments: groups=1 rows=3") {
		t.Errorf("summary = %q, want fragments groups=1 rows=3", sum)
	}
	if !strings.Contains(strings.Join(rep.logs, "\n"), "PLAN fragments folder=\""+fsFragBase(t)+"\"") {
		t.Errorf("no per-group plan line in %v", rep.logs)
	}
	for _, id := range ids {
		if fsSoftDeleted(t, s, id) {
			t.Errorf("dry run soft-deleted %s", id)
		}
	}
	if got := fsRowCount(t, s); got != before {
		t.Errorf("dry run changed book_file rows %d → %d", before, got)
	}
	if n := len(fsLedgerTypes(t, s, "op-dry")); n != 0 {
		t.Errorf("dry run wrote %d ledger types", n)
	}
}

// Category 1, apply: rows move onto the survivor, a row is created for each
// chapter path with none, shells are soft-deleted (never hard), and every
// change is journaled under the op id.
func TestFsRegroupFragments_ApplyMergesSoftDeletesAndJournals(t *testing.T) {
	s := regroupStore(t)
	ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	if err := s.CreateExternalIDMapping(&database.ExternalIDMapping{Source: "itunes", ExternalID: "PID-X", BookID: ids[2]}); err != nil {
		t.Fatalf("seed ext-id: %v", err)
	}
	before := fsRowCount(t, s)
	g := &fsGuardStore{pebbleAPI: s}
	plan := fsPlan(t, g)
	frag := fsGroupsOf(plan, fsCatFragments)
	if len(frag) != 1 {
		t.Fatalf("fragments groups = %d, want 1 (plan %s)", len(frag), plan.summary())
	}
	survivor := frag[0].SurvivorID

	rep := &opIDReporter{id: "op-frag"}
	res, err := fsApplyPlan(context.Background(), g, nil, fsQueue{}, plan, fsRegroupParams{}, rep)
	if err != nil {
		t.Fatalf("apply: %v (%s)", err, res)
	}
	files, _ := s.GetBookFiles(survivor)
	if len(files) != 3 {
		t.Fatalf("survivor has %d rows, want 3", len(files))
	}
	for _, f := range files {
		if _, n, _, ok := chapterPartsForTest(f.FilePath); !ok || f.TrackNumber != n {
			t.Errorf("row %q track = %d, want its folder number", f.FilePath, f.TrackNumber)
		}
	}
	shells := 0
	for _, id := range ids {
		if id == survivor {
			if fsSoftDeleted(t, s, id) {
				t.Errorf("survivor soft-deleted")
			}
			continue
		}
		shells++
		if !fsSoftDeleted(t, s, id) {
			t.Errorf("shell %s not soft-deleted", id)
		}
	}
	if g.hardDeletes.Load() != 0 {
		t.Errorf("hard DeleteBook called %d times", g.hardDeletes.Load())
	}
	if after := fsRowCount(t, s); after < before {
		t.Errorf("book_file rows decreased %d → %d", before, after)
	}
	sb, _ := s.GetBookByID(survivor)
	if sb.Title != "Knightfall" || sb.FilePath != fsFragBase(t) {
		t.Errorf("survivor = %q @ %q", sb.Title, sb.FilePath)
	}
	if id, _ := s.GetBookByExternalID("itunes", "PID-X"); id != survivor {
		t.Errorf("PID-X → %q, want survivor", id)
	}
	led := fsLedgerTypes(t, s, "op-frag")
	if led[fsChangeSoftDelete] != shells {
		t.Errorf("book_soft_delete rows = %d, want %d", led[fsChangeSoftDelete], shells)
	}
	// Two members had no row: each gets one on itself, then the shells' rows move.
	if led[fsChangeFileCreate] != 2 || led[fsChangeFileReassign] != 2 || res.RowsCreated != 2 || res.RowsMoved != 2 {
		t.Errorf("create/reassign rows = %d/%d (res %s), want 2/2", led[fsChangeFileCreate], led[fsChangeFileReassign], res)
	}
	if led[fsChangePrimaryDemote] != shells {
		t.Errorf("book_primary_demote rows = %d, want %d", led[fsChangePrimaryDemote], shells)
	}
	if led["metadata_update"] != 1 || led[fsChangePathUpdate] != 1 {
		t.Errorf("metadata_update/book_path_update rows = %d/%d, want 1/1 (title, path)",
			led["metadata_update"], led[fsChangePathUpdate])
	}
	if led[fsChangeExtIDs] != 1 {
		t.Errorf("external_id_reassign rows = %d, want 1 (PID-X)", led[fsChangeExtIDs])
	}
}

// chapterPartsForTest reads the folder number back out of a chapter path.
func chapterPartsForTest(p string) (string, int, string, bool) {
	dir := filepath.Base(filepath.Dir(p))
	i := strings.LastIndex(dir, " - ")
	if i < 0 {
		return "", 0, "", false
	}
	n, err := strconv.Atoi(dir[i+3:])
	return dir[:i], n, "", err == nil
}

// seedDuplicates seeds a multi-file owner at base (each file in its own chapter
// folder, i.e. also a layout book) plus one single-file shell per file.
func seedDuplicates(t *testing.T, s *database.PebbleStore, base string) (owner string, shells []string) {
	t.Helper()
	owner = fsSeedBook(t, s, "Metal Swarm", base+"/Metal Swarm - 1")
	for i := 1; i <= 3; i++ {
		p := fmt.Sprintf("%s/Metal Swarm - %d/103.mp3", base, i)
		fsSeedRow(t, s, owner, p)
		shells = append(shells, fsSeedBook(t, s, "", p))
	}
	return owner, shells
}

// Category 2: dry run classifies the shells as duplicates of the owner; apply
// soft-deletes them and leaves the owner and every row untouched.
func TestFsRegroupDuplicates_DryRunAndApplyRetireShellsOnly(t *testing.T) {
	s := regroupStore(t)
	owner, shells := seedDuplicates(t, s, "/lib/Kevin J. Anderson/Metal Swarm")
	before := fsRowCount(t, s)
	plan := fsPlan(t, s)
	dup := fsGroupsOf(plan, fsCatDuplicates)
	if len(dup) != 1 || dup[0].OwnerID != owner || dup[0].Rows != 3 {
		t.Fatalf("duplicates = %+v, want one group of 3 owned by %s (plan %s)", dup, owner, plan.summary())
	}
	rep := &fakeReporter{}
	reportFSRepairPlan(plan, true, rep)
	if !strings.Contains(strings.Join(rep.logs, "\n"), "PLAN duplicates") {
		t.Errorf("no duplicates plan line in %v", rep.logs)
	}

	g := &fsGuardStore{pebbleAPI: s}
	if _, err := fsApplyPlan(context.Background(), g, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-dup"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, id := range shells {
		if !fsSoftDeleted(t, s, id) {
			t.Errorf("shell %s not soft-deleted", id)
		}
	}
	if fsSoftDeleted(t, s, owner) {
		t.Errorf("owner soft-deleted")
	}
	if rows, _ := s.GetBookFiles(owner); len(rows) != 3 {
		t.Errorf("owner rows = %d, want 3", len(rows))
	}
	if after := fsRowCount(t, s); after != before {
		t.Errorf("book_file rows %d → %d, want unchanged", before, after)
	}
	if g.hardDeletes.Load() != 0 {
		t.Errorf("hard DeleteBook called")
	}
	if led := fsLedgerTypes(t, s, "op-dup"); led[fsChangeSoftDelete] != 3 {
		t.Errorf("ledger = %v, want 3 book_soft_delete", led)
	}
}

// Category 3: a book whose files each sit in their own chapter folder is
// detected and planned; the apply refuses and nothing on disk or in the DB
// moves.
func TestFsRegroupLayout_DetectedAndApplyRefuses(t *testing.T) {
	s := regroupStore(t)
	base := filepath.Join(t.TempDir(), "Stephen King", "The Shining")
	book := fsSeedBook(t, s, "The Shining", base+"/The Shining - 1")
	var paths []string
	for i := 1; i <= 10; i++ {
		dir := fmt.Sprintf("%s/The Shining - %d", base, i)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		p := dir + "/58.MP3"
		if err := os.WriteFile(p, []byte("audio"), 0o644); err != nil {
			t.Fatal(err)
		}
		fsSeedRow(t, s, book, p)
		paths = append(paths, p)
	}
	plan := fsPlan(t, s)
	lay := fsGroupsOf(plan, fsCatLayout)
	if len(lay) != 1 || lay[0].SurvivorID != book || len(lay[0].Moves) != 10 {
		t.Fatalf("layout = %+v, want one book with 10 moves (plan %s)", lay, plan.summary())
	}
	if got, want := lay[0].Moves[0].To, base+"/The Shining - 01.MP3"; got != want {
		t.Errorf("first target = %q, want %q", got, want)
	}
	if !strings.Contains(plan.summary(), "chapter_folder_layout (detection only): books=1 files=10") {
		t.Errorf("summary = %q", plan.summary())
	}

	rep := &opIDReporter{id: "op-lay"}
	_, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{Categories: []string{fsCatLayout}}, rep)
	if err == nil || !strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("layout apply err = %v, want the not-implemented refusal", err)
	}
	for _, p := range paths {
		if _, serr := os.Stat(p); serr != nil {
			t.Errorf("file %q moved: %v", p, serr)
		}
	}
	rows, _ := s.GetBookFiles(book)
	for _, r := range rows {
		if !slices.Contains(paths, r.FilePath) {
			t.Errorf("row repointed to %q", r.FilePath)
		}
	}
	if led := fsLedgerTypes(t, s, "op-lay"); len(led) != 0 {
		t.Errorf("refused apply wrote ledger rows %v", led)
	}
}

// Books under the iTunes tree or a configured protected path are refused in
// every category, before any read of their files.
func TestFsRegroupProtectedPath_Refused(t *testing.T) {
	old := libroot.ProtectedPathList()
	libroot.SetProtectedPathsForTest(t, []string{"/lib/protected"}...)
	t.Cleanup(func() { libroot.SetProtectedPathListForTest(old) })

	s := regroupStore(t)
	itunes := seedFragments(t, s, "/lib/books/itunes/Neil Gaiman/American Gods - American Gods", "American Gods", 3)
	prot := seedFragments(t, s, "/lib/protected/Neil Gaiman/Mythos", "Mythos", 2)
	layBook := fsSeedBook(t, s, "Kenobi", "/lib/books/itunes/John Jackson Miller/Kenobi/Kenobi - 1")
	for i := 1; i <= 2; i++ {
		fsSeedRow(t, s, layBook, fmt.Sprintf("/lib/books/itunes/John Jackson Miller/Kenobi/Kenobi - %d/102.mp3", i))
	}
	before := fsRowCount(t, s)

	plan := fsPlan(t, s)
	if n := len(fsGroupsOf(plan, fsCatProtected)); n != 3 {
		t.Fatalf("protected groups = %d, want 3 (plan %s)", n, plan.summary())
	}
	if n := len(fsGroupsOf(plan, fsCatFragments)) + len(fsGroupsOf(plan, fsCatLayout)); n != 0 {
		t.Fatalf("protected books leaked into appliable categories: %s", plan.summary())
	}
	if _, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-prot"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, id := range append(itunes, prot...) {
		if fsSoftDeleted(t, s, id) {
			t.Errorf("protected book %s soft-deleted", id)
		}
	}
	if after := fsRowCount(t, s); after != before {
		t.Errorf("rows %d → %d", before, after)
	}
	if led := fsLedgerTypes(t, s, "op-prot"); len(led) != 0 {
		t.Errorf("ledger %v, want none", led)
	}
}

// The apply refuses, before writing, when the stand-down cannot be acquired
// and when a library.scan is queued or running.
func TestFsRegroupApply_RefusesDuringScan(t *testing.T) {
	cases := []struct {
		name  string
		scan  *recordingScanController
		queue fsQueue
	}{
		{"stand-down not acquired", &recordingScanController{acquireErr: errors.New("scan would not park")}, fsQueue{}},
		{"library.scan running", &recordingScanController{renewOK: true},
			fsQueue{rows: []database.OperationV2Row{{ID: "scan-1", DefID: "library.scan", Status: "running"}}}},
		{"queue unreadable", &recordingScanController{renewOK: true}, fsQueue{err: errors.New("boom")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := regroupStore(t)
			ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
			before := fsRowCount(t, s)
			plan := fsPlan(t, s)
			if _, err := fsApplyPlan(context.Background(), s, tc.scan, tc.queue, plan, fsRegroupParams{}, &opIDReporter{id: "op-scan"}); err == nil {
				t.Fatalf("apply succeeded, want a refusal")
			}
			for _, id := range ids {
				if fsSoftDeleted(t, s, id) {
					t.Errorf("book %s soft-deleted during a refused apply", id)
				}
			}
			if after := fsRowCount(t, s); after != before {
				t.Errorf("rows %d → %d", before, after)
			}
		})
	}

	// And with a live lease the stand-down is held for the write phase.
	s := regroupStore(t)
	seedFragments(t, s, fsFragBase(t), "Knightfall", 2)
	c := &recordingScanController{renewOK: true}
	if _, err := fsApplyPlan(context.Background(), s, c, fsQueue{}, fsPlan(t, s), fsRegroupParams{}, &opIDReporter{id: "op-held"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if acq, rel, ren := c.counts(); acq != 1 || rel != 1 || ren < 1 {
		t.Errorf("stand-down acquires=%d releases=%d renews=%d, want 1/1/>=1", acq, rel, ren)
	}
}

// A path lookup error skips the group instead of being read as "no row"
// (which would create a second row for the same path), and an apply with no
// op id refuses because it could not journal.
func TestFsRegroupApply_LookupErrorSkipsGroupAndOpIDRequired(t *testing.T) {
	s := regroupStore(t)
	ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	before := fsRowCount(t, s)
	g := &fsGuardStore{pebbleAPI: s, lookupErr: errors.New("transient")}
	plan := fsPlan(t, g)

	if _, err := fsApplyPlan(context.Background(), g, nil, fsQueue{}, plan, fsRegroupParams{}, &fakeReporter{}); err == nil ||
		!strings.Contains(err.Error(), "operation id") {
		t.Fatalf("apply without op id: err = %v, want refusal", err)
	}
	res, err := fsApplyPlan(context.Background(), g, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-lookup"})
	if err == nil || res.Groups != 0 {
		t.Fatalf("apply with lookup errors: err=%v res=%s, want error and 0 groups", err, res)
	}
	for _, id := range ids {
		if fsSoftDeleted(t, s, id) {
			t.Errorf("book %s soft-deleted after a lookup error", id)
		}
	}
	if after := fsRowCount(t, s); after != before {
		t.Errorf("rows %d → %d", before, after)
	}
}

// Undo: reverting the apply's operation through the Activity Log revert engine
// clears every shell's deletion mark, moves each reassigned row back to the
// book it came from with its old track number, and restores the survivor's
// title and path. No row is deleted either way.
func TestFsRegroupFragments_RevertRestoresShellsAndRows(t *testing.T) {
	s := regroupStore(t)
	var ids []string
	for i := 1; i <= 3; i++ {
		p := fmt.Sprintf("%s/Knightfall - %d/%d.mp3", fsFragBase(t), i, 3)
		id := fsSeedBook(t, s, "", p)
		fsSeedRow(t, s, id, p)
		ids = append(ids, id)
	}
	owner := map[string]string{} // row id -> its book before the apply
	track := map[string]int{}
	for _, id := range ids {
		rows, err := s.GetBookFiles(id)
		if err != nil || len(rows) != 1 {
			t.Fatalf("seed rows of %s = %d (err=%v), want 1", id, len(rows), err)
		}
		owner[rows[0].ID] = id
		track[rows[0].ID] = rows[0].TrackNumber
	}
	before := fsRowCount(t, s)
	plan := fsPlan(t, s)
	frag := fsGroupsOf(plan, fsCatFragments)
	if len(frag) != 1 {
		t.Fatalf("fragments groups = %d, want 1 (plan %s)", len(frag), plan.summary())
	}
	survivor := frag[0].SurvivorID
	pre, _ := s.GetBookByID(survivor)
	preTitle, prePath := pre.Title, pre.FilePath

	if _, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-undo"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	led := fsLedgerTypes(t, s, "op-undo")
	if led[fsChangeFileReassign] != 2 || led[fsChangeSoftDelete] != 2 || led[fsChangeFileTrack] == 0 {
		t.Fatalf("ledger = %v, want 2 reassign, 2 soft-delete and track rows", led)
	}

	for _, id := range ids {
		if id != survivor && fsPrimary(t, s, id) {
			t.Errorf("retired shell %s is still primary", id)
		}
	}

	res, err := audiobooks.NewRevertService(s).RevertOperation("op-undo")
	if err != nil {
		t.Fatalf("revert: %v (%+v)", err, res)
	}
	for _, id := range ids {
		if !fsPrimary(t, s, id) {
			t.Errorf("book %s still demoted after revert", id)
		}
	}
	if res.Failed != 0 || res.NotRestorable != 0 || res.Restored != res.Total {
		t.Errorf("revert result = %+v, want every row restored", res)
	}
	for rowID, bookID := range owner {
		f, err := s.GetBookFileByID(bookID, rowID)
		if err != nil || f == nil {
			t.Errorf("row %s is not back on %s (err=%v)", rowID, bookID, err)
			continue
		}
		if f.TrackNumber != track[rowID] {
			t.Errorf("row %s track = %d, want %d", rowID, f.TrackNumber, track[rowID])
		}
	}
	for _, id := range ids {
		if fsSoftDeleted(t, s, id) {
			t.Errorf("book %s still soft-deleted after revert", id)
		}
	}
	if sb, _ := s.GetBookByID(survivor); sb.Title != preTitle || sb.FilePath != prePath {
		t.Errorf("survivor = %q @ %q after revert, want %q @ %q", sb.Title, sb.FilePath, preTitle, prePath)
	}
	if got := fsRowCount(t, s); got != before {
		t.Errorf("book_file rows %d -> %d across apply+revert", before, got)
	}
}

// Finding: two live members at one chapter path, neither with a row. The
// planner refuses the group, and the apply refuses it on its own too, instead
// of creating two rows for one file.
func TestFsRegroupFragments_SharedPathRefused(t *testing.T) {
	s := regroupStore(t)
	ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	b2, _ := s.GetBookByID(ids[1])
	twin := fsSeedBook(t, s, "", b2.FilePath)
	before := fsRowCount(t, s)
	plan := fsPlan(t, s)
	if n := len(fsGroupsOf(plan, fsCatFragments)); n != 0 {
		t.Fatalf("members sharing a path were classified fragments: %s", plan.summary())
	}
	fsForce(plan, fsCatFragments)
	if _, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-share"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := fsRowCount(t, s); got != before {
		t.Errorf("rows %d -> %d: the apply created rows for a shared path", before, got)
	}
	for _, id := range append(ids, twin) {
		if fsSoftDeleted(t, s, id) {
			t.Errorf("book %s soft-deleted", id)
		}
	}
}

// Finding: a member whose only row is at a path other than its Book.FilePath
// would get both a moved row and a created one; it is refused instead.
func TestFsRegroupFragments_RowPathDiffersRefused(t *testing.T) {
	s := regroupStore(t)
	ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	b3, _ := s.GetBookByID(ids[2])
	other := filepath.Join(filepath.Dir(b3.FilePath), "other.mp3")
	fsWriteFile(t, other)
	fsSeedRow(t, s, ids[2], other)
	before := fsRowCount(t, s)
	plan := fsPlan(t, s)
	if n := len(fsGroupsOf(plan, fsCatFragments)); n != 0 {
		t.Fatalf("a member whose row path differs was classified fragments: %s", plan.summary())
	}
	fsForce(plan, fsCatFragments)
	if _, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-differs"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := fsRowCount(t, s); got != before {
		t.Errorf("rows %d -> %d", before, got)
	}
	for _, id := range ids {
		if fsSoftDeleted(t, s, id) {
			t.Errorf("book %s soft-deleted", id)
		}
	}
}

// Findings: rows are created on the shell whose path they are, so a revert
// leaves each member owning exactly the row at its own path; track numbers
// come from each row's folder number with gaps kept (1, 2, 4).
func TestFsRegroupFragments_RevertAfterCreateLeavesRowsOnTheirBooks(t *testing.T) {
	s := regroupStore(t)
	base := fsFragBase(t)
	var ids []string
	for i, n := range []int{1, 2, 4} {
		p := fmt.Sprintf("%s/Knightfall - %d/%d.mp3", base, n, n)
		fsWriteFile(t, p)
		id := fsSeedBook(t, s, "", p)
		if i == 0 {
			fsSeedRow(t, s, id, p)
		}
		ids = append(ids, id)
	}
	before := fsRowCount(t, s)
	plan := fsPlan(t, s)
	frag := fsGroupsOf(plan, fsCatFragments)
	if len(frag) != 1 {
		t.Fatalf("fragments groups = %d, want 1 (plan %s)", len(frag), plan.summary())
	}
	survivor := frag[0].SurvivorID
	if _, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-create"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	rows, _ := s.GetBookFiles(survivor)
	if len(rows) != 3 {
		t.Fatalf("survivor has %d rows, want 3", len(rows))
	}
	for _, f := range rows {
		if _, n, _, ok := chapterPartsForTest(f.FilePath); !ok || f.TrackNumber != n {
			t.Errorf("row %q track = %d, want its folder number", f.FilePath, f.TrackNumber)
		}
	}
	led := fsLedgerTypes(t, s, "op-create")
	res, err := audiobooks.NewRevertService(s).RevertOperation("op-create")
	if err != nil {
		t.Fatalf("revert: %v (%+v)", err, res)
	}
	if res.Failed != 0 || res.NotRestorable != led[fsChangeFileCreate] {
		t.Errorf("revert = %+v, want no failures and only the %d create rows not restorable", res, led[fsChangeFileCreate])
	}
	for _, id := range ids {
		b, _ := s.GetBookByID(id)
		own, _ := s.GetBookFiles(id)
		if len(own) != 1 || own[0].FilePath != b.FilePath {
			t.Errorf("book %s owns %d rows after revert, want one at its own path", id, len(own))
		}
		if b.IsSoftDeleted() || !fsPrimary(t, s, id) {
			t.Errorf("book %s not restored", id)
		}
	}
	if got := fsRowCount(t, s); got != before+led[fsChangeFileCreate] {
		t.Errorf("rows = %d, want %d + %d created (none deleted)", got, before, led[fsChangeFileCreate])
	}
	if n := len(fsGroupsOf(fsPlan(t, s), fsCatDuplicates)); n != 0 {
		t.Errorf("after revert a re-plan finds %d duplicates groups, want 0", n)
	}
}

// Finding: the revert is compare-and-set. A survivor path and a track number
// edited after the apply are reported by the preflight and left alone.
func TestFsRegroupRevert_RefusesFieldsChangedSince(t *testing.T) {
	s := regroupStore(t)
	base := fsFragBase(t)
	var ids []string
	for i := 1; i <= 3; i++ {
		p := fmt.Sprintf("%s/Knightfall - %d/%d.mp3", base, i, 3)
		id := fsSeedBook(t, s, "", p)
		fsSeedRow(t, s, id, p)
		ids = append(ids, id)
	}
	plan := fsPlan(t, s)
	frag := fsGroupsOf(plan, fsCatFragments)
	if len(frag) != 1 {
		t.Fatalf("fragments groups = %d (plan %s)", len(frag), plan.summary())
	}
	survivor := frag[0].SurvivorID
	if _, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-drift"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	edited := base + "/edited"
	sb, _ := s.GetBookByID(survivor)
	sb.FilePath = edited
	if _, err := s.UpdateBook(sb.ID, sb); err != nil {
		t.Fatal(err)
	}
	rows, _ := s.GetBookFiles(survivor)
	rows[0].TrackNumber = 99
	if err := s.UpdateBookFile(rows[0].ID, &rows[0]); err != nil {
		t.Fatal(err)
	}

	report, err := preflightUndoConflicts(s, "op-drift")
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	changed := 0
	for _, it := range report.CheckFailed {
		if it.Reason == undo.ReasonChangedSince {
			changed++
		}
	}
	if changed != 2 {
		t.Errorf("preflight changed-since = %d (%+v), want 2 (path, track)", changed, report)
	}
	res, err := audiobooks.NewRevertService(s).RevertOperation("op-drift")
	if err == nil || res == nil || res.Failed < 2 {
		t.Fatalf("revert err=%v res=%+v, want the two edited rows refused", err, res)
	}
	if res.ChangedSince != 2 {
		t.Errorf("revert changed_since = %d, want 2 (%s)", res.ChangedSince, res.Summary())
	}
	if got, _ := s.GetBookByID(survivor); got.FilePath != edited {
		t.Errorf("revert overwrote the edited path with %q", got.FilePath)
	}
	for _, id := range ids {
		if f, _ := s.GetBookFileByID(id, rows[0].ID); f != nil && f.TrackNumber != 99 {
			t.Errorf("revert overwrote the edited track with %d", f.TrackNumber)
		}
	}
}

// Finding: the apply re-reads members under the merge lock. A survivor
// soft-deleted between the plan and the apply skips the group untouched.
func TestFsRegroupApply_SurvivorSoftDeletedMidRunSkipsGroup(t *testing.T) {
	s := regroupStore(t)
	ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	before := fsRowCount(t, s)
	plan := fsPlan(t, s)
	frag := fsGroupsOf(plan, fsCatFragments)
	if len(frag) != 1 {
		t.Fatalf("fragments groups = %d (plan %s)", len(frag), plan.summary())
	}
	survivor := frag[0].SurvivorID
	if err := merge.SoftDeleteBook(s, survivor); err != nil {
		t.Fatal(err)
	}
	res, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-mid"})
	if err != nil || res.Skipped != 1 || res.Groups != 0 {
		t.Fatalf("apply err=%v res=%s, want the group skipped", err, res)
	}
	for _, id := range ids {
		if id != survivor && fsSoftDeleted(t, s, id) {
			t.Errorf("shell %s retired onto a soft-deleted survivor", id)
		}
	}
	if got := fsRowCount(t, s); got != before {
		t.Errorf("rows %d -> %d", before, got)
	}
	if led := fsLedgerTypes(t, s, "op-mid"); len(led) != 0 {
		t.Errorf("ledger %v, want none", led)
	}
}

// Finding: shells are never retired in favour of a non-primary owner, in the
// plan or (re-checked) in the apply.
func TestFsRegroupDuplicates_NonPrimaryOwnerRefused(t *testing.T) {
	s := regroupStore(t)
	owner, shells := seedDuplicates(t, s, "/lib/Kevin J. Anderson/Metal Swarm")
	ob, _ := s.GetBookByID(owner)
	notPrimary := false
	ob.IsPrimaryVersion = &notPrimary
	if _, err := s.UpdateBook(owner, ob); err != nil {
		t.Fatal(err)
	}
	plan := fsPlan(t, s)
	if n := len(fsGroupsOf(plan, fsCatDuplicates)); n != 0 {
		t.Fatalf("duplicates of a non-primary owner were planned: %s", plan.summary())
	}
	for i := range plan.Groups {
		if plan.Groups[i].Category == fsCatMixed {
			plan.Groups[i].Category, plan.Groups[i].OwnerID = fsCatDuplicates, owner
		}
	}
	res, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-nonprim"})
	if err != nil || res.Skipped != 1 {
		t.Fatalf("apply err=%v res=%s, want the group skipped", err, res)
	}
	for _, id := range shells {
		if fsSoftDeleted(t, s, id) {
			t.Errorf("shell %s retired in favour of a non-primary owner", id)
		}
	}
}

// Finding: the op never adds a row for a file that is not on disk. The dry run
// flags it, and the apply refuses the group on its own too.
func TestFsRegroupFragments_MissingFileRefused(t *testing.T) {
	s := regroupStore(t)
	ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	b3, _ := s.GetBookByID(ids[2])
	if err := os.Remove(b3.FilePath); err != nil {
		t.Fatal(err)
	}
	before := fsRowCount(t, s)
	plan := fsPlan(t, s)
	if n := len(fsGroupsOf(plan, fsCatFragments)); n != 0 {
		t.Fatalf("a group with a missing file was classified fragments: %s", plan.summary())
	}
	rep := &fakeReporter{}
	reportFSRepairPlan(plan, true, rep)
	if !strings.Contains(strings.Join(rep.logs, "\n"), "not on disk") {
		t.Errorf("dry run does not flag the missing file: %v", rep.logs)
	}
	fsForce(plan, fsCatFragments)
	if _, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-missing"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := fsRowCount(t, s); got != before {
		t.Errorf("rows %d -> %d: a row was created for a missing file", before, got)
	}
}

// Finding: a re-run after an earlier merge (its survivor now sits at the book
// folder) refuses the leftover shells instead of splitting the book.
func TestFsRegroupFragments_EarlierSurvivorRefusesRerun(t *testing.T) {
	s := regroupStore(t)
	base := fsFragBase(t)
	seedFragments(t, s, base, "Knightfall", 3)
	fsSeedBook(t, s, "Knightfall", base)
	plan := fsPlan(t, s)
	if n := len(fsGroupsOf(plan, fsCatFragments)); n != 0 {
		t.Fatalf("leftover shells beside an earlier survivor were classified fragments: %s", plan.summary())
	}
	mixed := fsGroupsOf(plan, fsCatMixed)
	if len(mixed) != 1 || !strings.Contains(mixed[0].Reason, "earlier merge") {
		t.Errorf("mixed = %+v, want one group naming the earlier survivor", mixed)
	}
}

// Finding: protected paths are re-checked on the state the apply re-reads,
// not only on the plan snapshot.
func TestFsRegroupApply_ProtectedAfterPlanSkipsGroup(t *testing.T) {
	s := regroupStore(t)
	base := fsFragBase(t)
	seedFragments(t, s, base, "Knightfall", 3)
	before := fsRowCount(t, s)
	plan := fsPlan(t, s)
	if n := len(fsGroupsOf(plan, fsCatFragments)); n != 1 {
		t.Fatalf("fragments groups = %d (plan %s)", n, plan.summary())
	}
	old := libroot.ProtectedPathList()
	libroot.SetProtectedPathsForTest(t, []string{filepath.Dir(base)}...)
	t.Cleanup(func() { libroot.SetProtectedPathListForTest(old) })
	res, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-prot-late"})
	if err != nil || res.Skipped != 1 {
		t.Fatalf("apply err=%v res=%s, want the group skipped", err, res)
	}
	if got := fsRowCount(t, s); got != before {
		t.Errorf("rows %d -> %d", before, got)
	}
	if led := fsLedgerTypes(t, s, "op-prot-late"); len(led) != 0 {
		t.Errorf("ledger %v, want none", led)
	}
}

// fsOneFragmentsGroup plans the store and requires exactly one fragments group.
func fsOneFragmentsGroup(t *testing.T, s regroupSnapshotReader) (*fsRepairPlan, fsRepairGroup) {
	t.Helper()
	plan := fsPlan(t, s)
	frag := fsGroupsOf(plan, fsCatFragments)
	if len(frag) != 1 {
		t.Fatalf("fragments groups = %d, want 1 (plan %s)", len(frag), plan.summary())
	}
	return plan, frag[0]
}

// fsRequireUntouched checks that a skipped apply wrote nothing.
func fsRequireUntouched(t *testing.T, s *database.PebbleStore, ids []string, rowsBefore int, opID string) {
	t.Helper()
	for _, id := range ids {
		if fsSoftDeleted(t, s, id) {
			t.Errorf("book %s soft-deleted by a group that should have been skipped", id)
		}
	}
	if got := fsRowCount(t, s); got != rowsBefore {
		t.Errorf("rows %d -> %d", rowsBefore, got)
	}
	if led := fsLedgerTypes(t, s, opID); len(led) != 0 {
		t.Errorf("ledger %v, want none", led)
	}
}

// F1: the title revert is compare-and-set. A title the user edited after the
// apply is reported by the preflight and left alone by the revert.
func TestFsRegroupRevert_RefusesTitleEditedSince(t *testing.T) {
	s := regroupStore(t)
	seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	plan, g := fsOneFragmentsGroup(t, s)
	if _, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-title"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	sb, _ := s.GetBookByID(g.SurvivorID)
	if sb.Title != "Knightfall" {
		t.Fatalf("apply set title %q, want %q", sb.Title, "Knightfall")
	}
	sb.Title = "User Edited Title"
	if _, err := s.UpdateBook(sb.ID, sb); err != nil {
		t.Fatal(err)
	}
	report, err := preflightUndoConflicts(s, "op-title")
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	titleDrift := false
	for _, it := range report.CheckFailed {
		titleDrift = titleDrift || (it.ChangeType == "metadata_update" && it.Reason == undo.ReasonChangedSince)
	}
	if !titleDrift {
		t.Errorf("preflight does not report the edited title (safe=%d, check_failed=%+v)", report.Safe, report.CheckFailed)
	}
	res, err := audiobooks.NewRevertService(s).RevertOperation("op-title")
	if err == nil || res == nil || res.ChangedSince != 1 {
		t.Fatalf("revert err=%v res=%+v, want the edited title refused as changed since", err, res)
	}
	if got, _ := s.GetBookByID(g.SurvivorID); got.Title != "User Edited Title" {
		t.Errorf("revert overwrote the user's title with %q", got.Title)
	}
}

// F2: a book that appears at the book folder after the plan is re-checked
// under the merge lock; the apply does not leave two live books there.
func TestFsRegroupApply_BookAtFolderAfterPlanSkipsGroup(t *testing.T) {
	s := regroupStore(t)
	base := fsFragBase(t)
	ids := seedFragments(t, s, base, "Knightfall", 3)
	plan, _ := fsOneFragmentsGroup(t, s)
	late := fsSeedBook(t, s, "Knightfall", base)
	before := fsRowCount(t, s)
	res, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-late-book"})
	if err != nil || res.Skipped != 1 {
		t.Fatalf("apply err=%v res=%s, want the group skipped", err, res)
	}
	fsRequireUntouched(t, s, append(ids, late), before, "op-late-book")
}

// F3: a member demoted, or moved to another version group, after the plan is
// re-checked by the apply, which refuses on the planner's conditions.
func TestFsRegroupApply_VersionChangeAfterPlanSkipsGroup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(b []*database.Book)
	}{
		{"member demoted", func(b []*database.Book) {
			notPrimary := false
			b[2].IsPrimaryVersion = &notPrimary
		}},
		{"members in two version groups", func(b []*database.Book) {
			a, c := "vg-a", "vg-b"
			b[1].VersionGroupID, b[2].VersionGroupID = &a, &c
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := regroupStore(t)
			ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
			plan, _ := fsOneFragmentsGroup(t, s)
			books := make([]*database.Book, len(ids))
			for i, id := range ids {
				books[i], _ = s.GetBookByID(id)
			}
			tc.change(books)
			for _, b := range books {
				if _, err := s.UpdateBook(b.ID, b); err != nil {
					t.Fatal(err)
				}
			}
			before := fsRowCount(t, s)
			res, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-version"})
			if err != nil || res.Skipped != 1 {
				t.Fatalf("apply err=%v res=%s, want the group skipped", err, res)
			}
			fsRequireUntouched(t, s, ids, before, "op-version")
		})
	}
}

// F4: a member that gained a row after the plan (here at an unused chapter
// path, so no other check fires) makes the apply skip the group.
func TestFsRegroupApply_MemberRowsChangedAfterPlanSkipsGroup(t *testing.T) {
	s := regroupStore(t)
	base := fsFragBase(t)
	ids := seedFragments(t, s, base, "Knightfall", 3)
	plan, _ := fsOneFragmentsGroup(t, s)
	fsSeedRow(t, s, ids[0], base+"/Knightfall - 9/9.mp3")
	before := fsRowCount(t, s)
	res, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-gained"})
	if err != nil || res.Skipped != 1 {
		t.Fatalf("apply err=%v res=%s, want the group skipped", err, res)
	}
	fsRequireUntouched(t, s, ids, before, "op-gained")
}

// F5: fs-regroup-xml and every op that repoints or rewrites book_file rows
// declare overlapping write-sets, so the dispatcher never runs them together
// (a repoint between fs-regroup-xml's path lookup and its row create would
// put two rows on one file).
func TestFsRegroupXML_WriteSetExcludesBookFileWriters(t *testing.T) {
	p := &Plugin{}
	fs := p.fsRegroupXMLDef()
	if !slices.Contains(fs.Writes, sdk.ResBookFiles) || !slices.Contains(fs.Writes, sdk.ResBooks) {
		t.Fatalf("fs-regroup-xml Writes = %v, want books and book_files", fs.Writes)
	}
	for _, def := range []sdk.OperationDef{
		p.missingFileRepointDef(), p.recoverMissingFilesDef(), p.mergeSamePathDupesDef(), p.dedupeBookFileRowsDef(),
		p.repointMissingToFolderAudioDef(),
	} {
		if !slices.Contains(def.Writes, sdk.ResBookFiles) {
			t.Errorf("%s declares Writes %v, want book_files so it cannot run beside fs-regroup-xml", def.ID, def.Writes)
		}
	}
}

// F6: a member row outside a "<prefix> - N" chapter folder cannot be numbered
// and could collide with a chapter's track. GroupShatteredBooks only admits
// single-file chapter books and the planner requires a member's one row to be
// at its own path, so a real snapshot never yields one; the check guards the
// classification against that changing. The plan side is tested on a
// hand-built index, the apply side on a plan that recorded the row.
func TestFsRegroupFragments_FileOutsideChapterFolderRefused(t *testing.T) {
	base := fsFragBase(t)
	pa, pb := base+"/Knightfall - 1/1.mp3", base+"/Knightfall - 2/2.mp3"
	bonus := base + "/bonus.mp3"
	for _, f := range []string{pa, pb, bonus} {
		fsWriteFile(t, f)
	}
	target := regroup.FSRegroupTarget{BookFolder: base, Members: []regroup.FSBook{{ID: "a", FilePath: pa}, {ID: "b", FilePath: pb}}}
	idx := &fsFileIndex{
		primary: map[string]bool{"a": true, "b": true},
		files:   map[string][]fsFileRef{"a": {{ID: "r1", Path: pa}, {ID: "r2", Path: bonus}}},
	}
	if why := fsFragmentsRefusal(target, idx); !strings.Contains(why, "outside a chapter folder") {
		t.Errorf("plan refusal = %q, want the file outside a chapter folder refused", why)
	}

	s := regroupStore(t)
	ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	plan, g := fsOneFragmentsGroup(t, s)
	if err := s.CreateBookFile(&database.BookFile{BookID: ids[0], FilePath: bonus, TrackNumber: 2}); err != nil {
		t.Fatal(err)
	}
	for i := range plan.Groups {
		if plan.Groups[i].SurvivorID == g.SurvivorID {
			plan.Groups[i].PlanRows[ids[0]] = []string{bonus, ids0Path(t, s, ids[0])}
			sort.Strings(plan.Groups[i].PlanRows[ids[0]])
		}
	}
	before := fsRowCount(t, s)
	res, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-bonus"})
	if err != nil || res.Skipped != 1 {
		t.Fatalf("apply err=%v res=%s, want the group skipped", err, res)
	}
	fsRequireUntouched(t, s, ids, before, "op-bonus")
}

// ids0Path is a book's own file path.
func ids0Path(t *testing.T, s *database.PebbleStore, id string) string {
	t.Helper()
	b, err := s.GetBookByID(id)
	if err != nil || b == nil {
		t.Fatalf("book %s: %v", id, err)
	}
	return b.FilePath
}

// F2 (round 2): the book-folder re-check sees every live book at the folder,
// not only the one the single book:path index key names.
//
// The key belongs to the FIRST live book at a path: a later CreateBook or
// UpdateBook onto a path whose key names another live book leaves the key
// alone (pebble_store_book_path_owner.go). When the key's owner leaves, it is
// not handed on to the next live book there. So the miss this guards against
// is the owner leaving while a second live book stays: moved off (the key is
// deleted) or soft-deleted (the key names a dead book). In both shapes below
// GetBookByFilePath does not find the live book y that is still at the folder.
// Until the owner-checked key, the last writer took the key and the shapes
// were the other way round (the second book leaving).
func TestFsRegroupApply_BookAtFolderMissedByPathIndexSkipsGroup(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape func(t *testing.T, s *database.PebbleStore, base string) string // the live book left at the folder
	}{
		{"key owner moved off the folder", func(t *testing.T, s *database.PebbleStore, base string) string {
			x := fsSeedBook(t, s, "Knightfall", base)
			y := fsSeedBook(t, s, "Knightfall", base)
			xb, err := s.GetBookByID(x)
			if err != nil || xb == nil {
				t.Fatalf("book %s: %v", x, err)
			}
			xb.FilePath = base + " (moved)"
			if _, err := s.UpdateBook(x, xb); err != nil {
				t.Fatal(err)
			}
			return y
		}},
		{"key owner soft-deleted", func(t *testing.T, s *database.PebbleStore, base string) string {
			x := fsSeedBook(t, s, "Knightfall", base)
			y := fsSeedBook(t, s, "Knightfall", base)
			if err := merge.SoftDeleteBook(s, x); err != nil {
				t.Fatal(err)
			}
			return y
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := regroupStore(t)
			base := fsFragBase(t)
			ids := seedFragments(t, s, base, "Knightfall", 3)
			plan, _ := fsOneFragmentsGroup(t, s)
			x := tc.shape(t, s, base)
			if b, err := s.GetBookByFilePath(base); err == nil && b != nil && b.ID == x && !b.IsSoftDeleted() {
				t.Fatalf("precondition: the path index still names live book %s, so this is not the index-miss case", x)
			}
			before := fsRowCount(t, s)
			res, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-index-miss"})
			if err != nil || res.Skipped != 1 {
				t.Fatalf("apply err=%v res=%s, want the group skipped (live book %s is at the folder)", err, res, x)
			}
			fsRequireUntouched(t, s, append(ids, x), before, "op-index-miss")
		})
	}
}

// F1 (round 2): the three states of a metadata_update revert. A field that
// still holds NewValue is restored; one that already holds OldValue is already
// restored, so the row is marked reverted and not counted as changed since;
// anything else is refused as changed since, in the preview and the revert.
func TestFsRegroupRevert_TitleRevertStates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		title func(oldV, newV string) string // the title to leave on the survivor before the revert
		drift bool
	}{
		{"holds the new value: restored", func(_, newV string) string { return newV }, false},
		{"holds the old value: already restored", func(oldV, _ string) string { return oldV }, false},
		{"holds neither: refused", func(_, _ string) string { return "User Edited Title" }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := regroupStore(t)
			seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
			plan, g := fsOneFragmentsGroup(t, s)
			if _, err := fsApplyPlan(context.Background(), s, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-states"}); err != nil {
				t.Fatalf("apply: %v", err)
			}
			changes, err := s.GetOperationChanges("op-states")
			if err != nil {
				t.Fatal(err)
			}
			var rowID, oldV, newV string
			for _, c := range changes {
				if c.ChangeType == "metadata_update" && c.FieldName == "title" {
					rowID, oldV, newV = c.ID, c.OldValue, c.NewValue
				}
			}
			if rowID == "" || oldV == newV {
				t.Fatalf("no title row with distinct old/new values (id=%q old=%q new=%q)", rowID, oldV, newV)
			}
			set := tc.title(oldV, newV)
			sb, _ := s.GetBookByID(g.SurvivorID)
			sb.Title = set
			if _, err := s.UpdateBook(sb.ID, sb); err != nil {
				t.Fatal(err)
			}

			report, err := preflightUndoConflicts(s, "op-states")
			if err != nil {
				t.Fatalf("preflight: %v", err)
			}
			flagged := false
			for _, it := range report.CheckFailed {
				flagged = flagged || (it.ChangeType == "metadata_update" && it.Reason == undo.ReasonChangedSince)
			}
			if flagged != tc.drift {
				t.Errorf("preflight flags the title as changed since = %v, want %v (%+v)", flagged, tc.drift, report.CheckFailed)
			}

			res, _ := audiobooks.NewRevertService(s).RevertOperation("op-states")
			if res == nil {
				t.Fatal("revert returned no result")
			}
			wantDrift := 0
			if tc.drift {
				wantDrift = 1
			}
			if res.ChangedSince != wantDrift || res.Failed != wantDrift {
				t.Errorf("revert failed=%d changed_since=%d, want %d and %d (%s)", res.Failed, res.ChangedSince, wantDrift, wantDrift, res.Summary())
			}
			wantTitle := oldV
			if tc.drift {
				wantTitle = set
			}
			if got, _ := s.GetBookByID(g.SurvivorID); got.Title != wantTitle {
				t.Errorf("title after revert = %q, want %q", got.Title, wantTitle)
			}
			after, _ := s.GetOperationChanges("op-states")
			marked := false
			for _, c := range after {
				marked = marked || (c.ID == rowID && c.RevertedAt != nil)
			}
			if marked == tc.drift {
				t.Errorf("title row marked reverted = %v, want %v", marked, !tc.drift)
			}
		})
	}
}

// The book-folder re-check fails closed: a LiveBookIDsAtPath error counts the
// group as an error and applies nothing. It is never read as a free folder.
func TestFsRegroupApply_BookFolderLookupErrorFailsGroup(t *testing.T) {
	s := regroupStore(t)
	ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	plan, _ := fsOneFragmentsGroup(t, s)
	before := fsRowCount(t, s)
	g := &fsGuardStore{pebbleAPI: s, atPathErr: errors.New("book_atpath read failed")}
	res, err := fsApplyPlan(context.Background(), g, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-atpath-err"})
	if err == nil || res.Errors != 1 || res.Groups != 0 || res.Skipped != 0 {
		t.Fatalf("apply err=%v res=%s, want an error, errors=1 and no group applied", err, res)
	}
	if n := g.hardDeletes.Load(); n != 0 {
		t.Errorf("hard deletes = %d, want 0", n)
	}
	fsRequireUntouched(t, s, ids, before, "op-atpath-err")
}

// A live book other than the survivor at the book folder refuses the group,
// even when only LiveBookIDsAtPath reports it (the single path index key
// would not).
func TestFsRegroupApply_OtherLiveBookAtFolderRefusesGroup(t *testing.T) {
	s := regroupStore(t)
	ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	plan, grp := fsOneFragmentsGroup(t, s)
	before := fsRowCount(t, s)
	g := &fsGuardStore{pebbleAPI: s, atPathIDs: []string{grp.SurvivorID, "other-live-book"}}
	res, err := fsApplyPlan(context.Background(), g, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-atpath-other"})
	if err != nil || res.Skipped != 1 || res.Groups != 0 || res.Errors != 0 {
		t.Fatalf("apply err=%v res=%s, want the group skipped and nothing applied", err, res)
	}
	fsRequireUntouched(t, s, ids, before, "op-atpath-other")
}

// opJournalFailStore fails CreateOperationChange for one change type.
type opJournalFailStore struct {
	*fsGuardStore
	failType string
}

func (s *opJournalFailStore) CreateOperationChange(c *database.OperationChange) error {
	if c.ChangeType == s.failType {
		return errors.New("synthetic ledger write failure")
	}
	return s.fsGuardStore.CreateOperationChange(c)
}

// The soft-delete is journaled before it is written: when the row cannot be
// written the shell stays live (a trashed shell with no ledger row is one the
// purge may hard-delete while the regroup can no longer be reverted), and the
// step is counted, not applied.
func TestFsRegroupDuplicates_ShellStaysLiveWhenItsSoftDeleteCannotBeJournaled(t *testing.T) {
	s := regroupStore(t)
	_, shells := seedDuplicates(t, s, "/lib/Kevin J. Anderson/Metal Swarm")
	plan := fsPlan(t, s)
	g := &opJournalFailStore{fsGuardStore: &fsGuardStore{pebbleAPI: s}, failType: fsChangeSoftDelete}
	if _, err := fsApplyPlan(context.Background(), g, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-nojournal"}); err == nil || !strings.Contains(err.Error(), "errors during fs-regroup apply") {
		t.Fatalf("apply err = %v, want the step failures reported", err)
	}
	for _, id := range shells {
		if fsSoftDeleted(t, s, id) {
			t.Errorf("shell %s was soft-deleted although its ledger row could not be written", id)
		}
	}
	if led := fsLedgerTypes(t, s, "op-nojournal"); led[fsChangeSoftDelete] != 0 {
		t.Errorf("ledger = %v, want no book_soft_delete rows", led)
	}
}

// The order is journal first: a soft-delete that FAILS after its row was
// written voids that row, so it never holds a book that was never retired.
func TestFsRegroupDuplicates_FailedSoftDeleteVoidsItsJournaledRow(t *testing.T) {
	s := regroupStore(t)
	_, shells := seedDuplicates(t, s, "/lib/Kevin J. Anderson/Metal Swarm")
	plan := fsPlan(t, s)
	g := &softDeleteFailStore{fsGuardStore: &fsGuardStore{pebbleAPI: s}}
	if _, err := fsApplyPlan(context.Background(), g, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-sdfail"}); err == nil || !strings.Contains(err.Error(), "errors during fs-regroup apply") {
		t.Fatalf("apply err = %v, want the step failures reported", err)
	}
	for _, id := range shells {
		if fsSoftDeleted(t, s, id) {
			t.Errorf("shell %s soft-deleted despite the injected failure", id)
		}
	}
	changes, err := s.GetOperationChanges("op-sdfail")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range changes {
		if c.ChangeType == fsChangeSoftDelete {
			n++
			if c.RevertedAt == nil {
				t.Errorf("soft-delete row %s for %s was not voided", c.ID, c.BookID)
			}
		}
	}
	if n != len(shells) {
		t.Errorf("journaled %d soft-delete rows, want %d (journal comes first)", n, len(shells))
	}
}

// softDeleteFailStore fails the ModifyBook merge.SoftDeleteBook uses for a
// soft-delete, and no other.
type softDeleteFailStore struct{ *fsGuardStore }

func (s *softDeleteFailStore) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	probe := &database.Book{}
	if err := fn(probe); err == nil && probe.MarkedForDeletion != nil && *probe.MarkedForDeletion {
		return nil, errors.New("synthetic soft-delete failure")
	}
	return s.fsGuardStore.ModifyBook(id, fn)
}

// softDeleteLandsThenFailsStore reports an error for the soft-delete write,
// having committed it when landed is set (a store that wrote and lost the
// acknowledgement). With failReread set, the read of the shell after that error
// fails too.
type softDeleteLandsThenFailsStore struct {
	*fsGuardStore
	landed     bool
	failReread bool
	failed     sync.Map // ids whose soft-delete write has errored
}

func (s *softDeleteLandsThenFailsStore) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	probe := &database.Book{}
	if err := fn(probe); err == nil && probe.MarkedForDeletion != nil && *probe.MarkedForDeletion {
		if s.landed {
			if _, werr := s.fsGuardStore.ModifyBook(id, fn); werr != nil {
				return nil, werr
			}
		}
		s.failed.Store(id, true)
		return nil, errors.New("synthetic soft-delete error")
	}
	return s.fsGuardStore.ModifyBook(id, fn)
}

func (s *softDeleteLandsThenFailsStore) GetBookByID(id string) (*database.Book, error) {
	if _, failed := s.failed.Load(id); s.failReread && failed {
		return nil, errors.New("synthetic re-read failure")
	}
	return s.fsGuardStore.GetBookByID(id)
}

// A soft-delete that returns an error but landed leaves a TRASHED shell. Its
// journal row is the only way back (the purge's undo hold finds the shell by
// it), so it must not be voided; and when the shell cannot be re-read to tell
// whether the write landed, the row is kept too (fail closed).
func TestFsRegroupDuplicates_SoftDeleteErrorKeepsItsJournalRowUnlessTheShellReadsLive(t *testing.T) {
	for _, tc := range []struct {
		name       string
		landed     bool
		failReread bool
		wantTrash  bool
	}{
		{"write-landed-reads-back-trashed", true, false, true},
		{"write-did-not-land-but-reread-fails", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := regroupStore(t)
			_, shells := seedDuplicates(t, s, "/lib/Kevin J. Anderson/Metal Swarm")
			plan := fsPlan(t, s)
			g := &softDeleteLandsThenFailsStore{fsGuardStore: &fsGuardStore{pebbleAPI: s}, landed: tc.landed, failReread: tc.failReread}
			opID := "op-sdkept-" + tc.name
			if _, err := fsApplyPlan(context.Background(), g, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: opID}); err == nil || !strings.Contains(err.Error(), "errors during fs-regroup apply") {
				t.Fatalf("apply err = %v, want the step failures reported", err)
			}
			for _, id := range shells {
				if got := fsSoftDeleted(t, s, id); got != tc.wantTrash {
					t.Errorf("shell %s soft-deleted = %v, want %v", id, got, tc.wantTrash)
				}
			}
			changes, err := s.GetOperationChanges(opID)
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, c := range changes {
				if c.ChangeType == fsChangeSoftDelete {
					n++
					if c.RevertedAt != nil {
						t.Errorf("soft-delete row %s for %s was voided although the shell may be trashed", c.ID, c.BookID)
					}
				}
			}
			if n != len(shells) {
				t.Errorf("journaled %d soft-delete rows, want %d", n, len(shells))
			}
		})
	}
}

// TestPlanFSRepair_ClassifiesOnTheCallersLoopRunner (review M3): the plan's
// classification pass runs on the loop runner the caller hands in, at the CPU
// parallelism HEAD sized it at, collecting errors. It used to call
// registry.RunItems with runtime.NumCPU() itself, so a native run's
// classification was a second, untracked pool beside its own loop.
func TestPlanFSRepair_ClassifiesOnTheCallersLoopRunner(t *testing.T) {
	s := regroupStore(t)
	seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	want := fsPlan(t, s)

	rep := &fakeReporter{}
	head := t6g4RunEachHEAD(rep)
	var calls []t6g4EachOpts
	var items []int
	each := func(ctx context.Context, n int, o t6g4EachOpts, fn func(context.Context, int) error) error {
		calls = append(calls, o)
		items = append(items, n)
		return head(ctx, n, o, fn)
	}
	got, err := planFSRepair(context.Background(), s, rep, each)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || items[0] < 1 {
		t.Fatalf("classification loop runner calls = %d over %v items, want one call over at least one job", len(calls), items)
	}
	if calls[0].Concurrency != t6g4CPU || !calls[0].Collect {
		t.Errorf("classification options = %+v, want t6g4CPU concurrency and Collect", calls[0])
	}
	if len(got.Groups) != len(want.Groups) || got.summary() != want.summary() {
		t.Errorf("plan through the caller's runner = %q (%d groups), want %q (%d groups)", got.summary(), len(got.Groups), want.summary(), len(want.Groups))
	}
}

// fsNativeStore answers the two snapshot reads the classification pass makes from
// a real PebbleStore and everything else empty (zeroT6G4Store).
type fsNativeStore struct {
	zeroT6G4Store
	ps *database.PebbleStore
}

func (s fsNativeStore) GetAllBooksFullFrom(afterID string, limit int) ([]database.Book, error) {
	return s.ps.GetAllBooksFullFrom(afterID, limit)
}

func (s fsNativeStore) GetAllBookFilesCore() ([]database.BookFileCore, error) {
	return s.ps.GetAllBookFilesCore()
}

// TestFsRegroupKind_NativePreviewClassifiesAtDeclaredCPUParallelism (review M3):
// the native preview's classification pass runs on the run's own tasks.RunItems,
// so it holds CPU slots from the run's pool (taskstest.FakeRun counts them).
func TestFsRegroupKind_NativePreviewClassifiesAtDeclaredCPUParallelism(t *testing.T) {
	s := regroupStore(t)
	seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	deps := t6g4Deps{
		Store:     fsNativeStore{ps: s},
		NewWriter: func(tasks.Writer) t6g4Writer { return recT6G4Writer{rec: &t6g4Calls{}} },
	}
	def := t6g4KindByName(t, t6g4KindsUnchecked(deps, nil), fsRegroupKind)
	host, rc := newT6G4RC(fsRegroupKind, tasks.ModePreview, &t6g4RunWriter{})
	if _, err := runT6G4Kind(t, def, rc, ""); err != nil {
		t.Fatal(err)
	}
	if acquires, _ := host.CPUStats(); acquires < 1 {
		t.Errorf("CPU slot acquisitions = %d, want the classification pass to run on the run's CPU-parallel loop", acquires)
	}
}

// TestT6G4FSRegroupKind_LiveApplyStandsTheScanDown: the native kind parks the
// scan with the run's own stand-down (rc.StandDown over t6g4Deps.StandDownKey,
// not the registry's controller the flip removes), so a live run over a real
// store with a fragments group to repair holds the scan key once, keeps the hold
// renewed while it writes, and releases it when the apply ends. The apply's own
// tests call t6g4ApplyFSRepairPlan with a service they pass in; none runs the
// kind, so a shell that dropped the stand-down (which the kind's own
// "StandDownKey is not set" refusal does not catch, because it reads the key)
// would apply beside a running scan and pass all of them. The store is HEAD's
// complete adapter over a real store, so the plan finds the group and the apply
// writes it.
func TestT6G4FSRegroupKind_LiveApplyStandsTheScanDown(t *testing.T) {
	s := regroupStore(t)
	seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	ops := New(fakeDeps{store: s}).deps.OpsStore()
	deps := t6g4Deps{
		Store:        headT6G4Store{OpsStore: ops, deps: fakeDeps{store: s}},
		StandDownKey: t6g4ScanKey,
		NewWriter:    func(tasks.Writer) t6g4Writer { return headT6G4Writer{store: ops} },
	}
	def := t6g4KindByName(t, t6g4KindsUnchecked(deps, nil), fsRegroupKind)
	h, rc := newT6G4RC(fsRegroupKind, tasks.ModeLive, &t6g4RunWriter{})

	_, err := runT6G4Kind(t, def, rc, "")

	keys, renews, releases := h.standDownTally()
	if !slices.Equal(keys, []tasks.Key{t6g4ScanKey}) || releases != 1 || renews < 1 {
		t.Fatalf("stand-down keys=%v renews=%d releases=%d, want [%s] held once, renewed at least once, released once (run error: %v)", keys, renews, releases, t6g4ScanKey, err)
	}
	if err != nil {
		t.Fatalf("the live apply failed: %v", err)
	}
}

// fsQueueHost is g4HostSpy with an operation queue that holds nothing, so a
// live apply can verify no library scan is active.
type fsQueueHost struct{ g4HostSpy }

func (fsQueueHost) OperationQueueStore() OpQueueReader { return fsQueue{} }

// TestT6G4FSRegroupKind_ProductionDepsCarryShellState runs the native kind
// with the deps production builds (newT6G4Deps over the ops store), so the
// follow goes through booksT6G4Writer and its gate under the kind's own
// Effects: a retired shell's sync id resolves to the survivor and each retire
// journals its follow row under the run's id.
func TestT6G4FSRegroupKind_ProductionDepsCarryShellState(t *testing.T) {
	s := regroupStore(t)
	ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	syncIDs := map[string]string{}
	for _, id := range ids {
		sid, err := s.MintOrGetSyncID(id)
		require.NoError(t, err)
		syncIDs[id] = sid
	}
	ops := New(fakeDeps{store: s}).deps.OpsStore()
	deps := newT6G4Deps(ops, fsQueueHost{g4HostSpy{root: t.TempDir()}}, t6g4ScanKey)
	def := t6g4KindByName(t, t6g4KindsUnchecked(deps, nil), fsRegroupKind)
	writer := writertest.New(def, tasks.ModeLive)
	_, rc := newT6G4RC(fsRegroupKind, tasks.ModeLive, writer)

	_, err := runT6G4Kind(t, def, rc, "")

	require.NoError(t, err)
	require.NoError(t, writer.RequireClean())
	var survivors []string
	for _, id := range ids {
		if !fsSoftDeleted(t, s, id) {
			survivors = append(survivors, id)
		}
	}
	require.Len(t, survivors, 1, "two shells are retired into one survivor")
	for _, id := range ids {
		require.Equal(t, survivors[0], fsSyncTarget(t, s, syncIDs[id]), "book %s", id)
	}
	require.Equal(t, 2, fsLedgerTypes(t, s, string(rc.RunID()))[undo.ChangeTypeUserStateFollow])
}

// TestT6G4FSRegroupKind_ALostStandDownAbortsAndSaysWhy: the run's hold fails its
// first renewal, so the apply stops before it writes a group, and the error says
// which failure it was: a lapsed lease (the scanner may already be running) or a
// marker the store would not take (the lease is the run's, a crash would no longer
// keep the scan parked). Both abort; the wording is the operator's only clue.
func TestT6G4FSRegroupKind_ALostStandDownAbortsAndSaysWhy(t *testing.T) {
	for _, c := range []struct {
		name     string
		renewErr error
		want     string
		notWant  string
	}{
		{"the lease lapsed", fmt.Errorf("%w: the lease on %s lapsed", tasks.ErrHoldLost, t6g4ScanKey),
			"scan stand-down lease lapsed after 0 groups", "marker"},
		{"the marker write failed", errors.New("pebble: disk full"),
			"scan stand-down marker could not be written (pebble: disk full) after 0 groups", "lease lapsed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := regroupStore(t)
			seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
			ops := New(fakeDeps{store: s}).deps.OpsStore()
			deps := t6g4Deps{
				Store:        headT6G4Store{OpsStore: ops, deps: fakeDeps{store: s}},
				StandDownKey: t6g4ScanKey,
				NewWriter:    func(tasks.Writer) t6g4Writer { return headT6G4Writer{store: ops} },
			}
			def := t6g4KindByName(t, t6g4KindsUnchecked(deps, nil), fsRegroupKind)
			h, rc := newT6G4RC(fsRegroupKind, tasks.ModeLive, &t6g4RunWriter{})
			h.failRenewals(c.renewErr)

			_, err := runT6G4Kind(t, def, rc, "")

			if err == nil {
				t.Fatal("the apply succeeded with its stand-down lost")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("the abort says %q, want it to contain %q", err, c.want)
			}
			if strings.Contains(err.Error(), c.notWant) {
				t.Errorf("the abort says %q, which names the other failure (%q)", err, c.notWant)
			}
			if _, _, releases := h.standDownTally(); releases != 1 {
				t.Errorf("the hold was released %d times, want once", releases)
			}
		})
	}
}

// fsStoreFollower is fsShellFollower over a plain store, for the tests that
// hand the apply the store itself. Production hands it the gated books writer
// (booksT6G4Writer), which TestT6G4FSRegroupKind_ProductionDepsCarryShellState
// runs.
type fsStoreFollower struct{ src any }

func (f fsStoreFollower) FollowRetiredShell(opID, shellID, survivorID string, slice merge.SliceMapping) error {
	return followRetiredShell(f.src, opID, shellID, survivorID, slice)
}

// fsApplyPlan applies a plan on HEAD's loop runner, the way HEAD's shell does:
// the group loop is registry.RunItems over the same reporter the apply reports
// to. It is the one place the tests name that pairing.
func fsApplyPlan(ctx context.Context, store fsRepairStore, scan ScanController, queue OpQueueReader,
	plan *fsRepairPlan, params fsRegroupParams, reporter sdk.Reporter,
) (fsRepairResult, error) {
	return t6g4ApplyFSRepairPlan(ctx, store, fsStoreFollower{src: store}, scan, queue, t6g4RunEachHEAD(reporter), plan, params, reporter)
}

// The resume hazard: limit is the canary, and an applied group leaves the plan.
// An apply of limit 2 over three duplicate groups applied one and was
// interrupted (its next checkpoint could not be saved); a plain re-run would
// apply the NEXT two, three in all. The resume restores the one group it spent
// and applies ONE more.
func TestFsRegroupApply_AResumedApplyTakesOnlyWhatLimitHasLeft(t *testing.T) {
	s := regroupStore(t)
	for _, base := range []string{"/lib/A/Metal Swarm", "/lib/B/Metal Swarm", "/lib/C/Metal Swarm"} {
		seedDuplicates(t, s, base)
	}
	plan := fsPlan(t, s)
	if n := len(fsGroupsOf(plan, fsCatDuplicates)); n != 3 {
		t.Fatalf("duplicate groups = %d, want 3 (plan %s)", n, plan.summary())
	}
	rep := &capReporter{opIDReporter: opIDReporter{id: "op-dup-resume"}}
	saves := 0
	params := fsRegroupParams{Limit: 2, resume: runcap.Resume{Save: func(v any) error {
		if saves++; saves > 1 {
			return errors.New("the restart")
		}
		return rep.Checkpoint(v)
	}}}
	g := &fsGuardStore{pebbleAPI: s}
	res, err := fsApplyPlan(context.Background(), g, nil, fsQueue{}, plan, params, rep)
	if err == nil || res.Groups != 1 {
		t.Fatalf("first attempt: groups %d err %v, want 1 group and the stop", res.Groups, err)
	}

	resume, err := (&ckptHeadRun{t: t, raw: resumedParams(t, `{"dryRun":false,"limit":2}`, rep.checkpoint())}).resume()
	if err != nil || resume.Applied != 1 {
		t.Fatalf("resume = %+v %v, want 1 spent", resume, err)
	}
	plan = fsPlan(t, s)
	if n := len(fsGroupsOf(plan, fsCatDuplicates)); n != 2 {
		t.Fatalf("after the first attempt %d groups are left, want 2", n)
	}
	res, err = fsApplyPlan(context.Background(), g, nil, fsQueue{}, plan, fsRegroupParams{Limit: 2, resume: resume}, rep)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if res.Groups != 1 {
		t.Fatalf("resume applied %d groups, want 1: limit 2, one spent before the restart", res.Groups)
	}
	if n := len(fsGroupsOf(fsPlan(t, s), fsCatDuplicates)); n != 1 {
		t.Fatalf("%d groups left, want 1 for the next run", n)
	}
}
