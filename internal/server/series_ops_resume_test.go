// file: internal/server/series_ops_resume_test.go
// guid: a9e39fb3-7a9d-45fa-ae40-1963f2941aff

package server

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// resumableNormalize behaves like the real normalize pass where it matters for a
// restart: the renames commit once, so a second call finds no contaminated name
// and returns no worklist.
type resumableNormalize struct {
	*dedupCallLog
	renamed      bool
	books        []string
	positions    map[string]int
	gotPositions []map[string]int
	// killAfterPlan stops the first call after it reports its plan and
	// commits the renames, as a process kill inside the rename pass would.
	killAfterPlan bool
	cancel        context.CancelFunc
	// killAfterOrganize cancels the run once this book has been organized.
	killAfterOrganize string
	writeBack         [][]string
}

func (f *resumableNormalize) PlanSeriesNormalize() ([]seriesNormalizeAction, error) {
	return nil, nil
}

func (f *resumableNormalize) NormalizeSeries(ctx context.Context, _ string, prior map[string]int, planned func([]string, map[string]int)) ([]string, error) {
	f.add("Normalize")
	f.gotPositions = append(f.gotPositions, prior)
	if f.renamed {
		return nil, nil
	}
	if planned != nil {
		planned(f.books, f.positions)
	}
	f.renamed = true
	if f.killAfterPlan {
		f.killAfterPlan = false
		f.cancel()
		return f.books, ctx.Err()
	}
	return f.books, nil
}

func (f *resumableNormalize) GetBookByID(id string) (*database.Book, error) {
	return &database.Book{ID: id}, nil
}

func (f *resumableNormalize) InvalidateSeriesCache() {}

func (f *resumableNormalize) OrganizeBook(b *database.Book, _ string) error {
	f.add("Organize(%s)", b.ID)
	if b.ID == f.killAfterOrganize {
		f.killAfterOrganize = ""
		f.cancel()
	}
	return nil
}

func (f *resumableNormalize) WriteBackBooks(_ context.Context, _ string, ids []string, _ bool, _ int, _ operations.ProgressReporter, _ func(string)) error {
	f.writeBack = append(f.writeBack, append([]string(nil), ids...))
	return nil
}

// runNormalizeAttempt runs one attempt from the JSON checkpoint saved (nil for a
// fresh run) and returns the JSON of the last checkpoint it saved. The JSON
// round trip is both resume paths: HEAD overlays it onto params, the native
// kind decodes it with rc.Restore.
func runNormalizeAttempt(t *testing.T, ctx context.Context, f *resumableNormalize, saved []byte) ([]byte, error) {
	t.Helper()
	var ck seriesNormalizeCheckpoint
	if saved != nil {
		if err := json.Unmarshal(saved, &ck); err != nil {
			t.Fatal(err)
		}
	}
	env := dedupTestEnv(true, "op-n", nil)
	last := saved
	env.Checkpoint = func(v any) error {
		b, err := json.Marshal(v)
		last = b
		return err
	}
	err := seriesNormalizeCore(ctx, ck, seriesNormalizeEnv{t7Env: env, Store: f, Writer: f})
	return last, err
}

func organizedBooks(calls []string) []string {
	var out []string
	for _, c := range calls {
		if len(c) > len("Organize(") && c[:len("Organize(")] == "Organize(" {
			out = append(out, c[len("Organize("):len(c)-1])
		}
	}
	return out
}

// A kill after the renames commit used to strand the books: the re-run found no
// contaminated name and never organized or retagged them. The checkpoint
// written before the first rename carries the worklist and the stripped
// positions to the resumed run.
func TestSeriesNormalize_ResumeAfterKillInRenamePass(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := &resumableNormalize{
		dedupCallLog:  &dedupCallLog{},
		books:         []string{"b1", "b2", "b3"},
		positions:     map[string]int{"b1": 5},
		killAfterPlan: true,
		cancel:        cancel,
	}
	saved, err := runNormalizeAttempt(t, ctx, f, nil)
	if err == nil {
		t.Fatal("the interrupted attempt reported success")
	}
	if len(organizedBooks(f.calls)) != 0 || len(f.writeBack) != 0 {
		t.Fatalf("interrupted attempt organized %v / wrote back %v", organizedBooks(f.calls), f.writeBack)
	}

	f.calls = nil
	if _, err := runNormalizeAttempt(t, context.Background(), f, saved); err != nil {
		t.Fatalf("resumed run: %v", err)
	}
	if got := organizedBooks(f.calls); !reflect.DeepEqual(got, []string{"b1", "b2", "b3"}) {
		t.Fatalf("resumed run organized %v, want every book of the renamed series", got)
	}
	if len(f.writeBack) != 1 || !reflect.DeepEqual(f.writeBack[0], []string{"b1", "b2", "b3"}) {
		t.Fatalf("resumed run wrote back %v", f.writeBack)
	}
	if got := f.gotPositions[1]; !reflect.DeepEqual(got, map[string]int{"b1": 5}) {
		t.Fatalf("resumed normalize got positions %v, want the stripped ones of the first attempt", got)
	}
}

// A kill in the organize loop resumes at the cursor: the books already
// organized are not visited again and the rest are.
func TestSeriesNormalize_ResumeAfterKillInOrganize(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := &resumableNormalize{
		dedupCallLog:      &dedupCallLog{},
		books:             []string{"b1", "b2", "b3", "b4"},
		killAfterOrganize: "b2",
		cancel:            cancel,
	}
	saved, err := runNormalizeAttempt(t, ctx, f, nil)
	if err == nil {
		t.Fatal("the interrupted attempt reported success")
	}
	if got := organizedBooks(f.calls); !reflect.DeepEqual(got, []string{"b1", "b2"}) {
		t.Fatalf("first attempt organized %v", got)
	}

	f.calls = nil
	if _, err := runNormalizeAttempt(t, context.Background(), f, saved); err != nil {
		t.Fatalf("resumed run: %v", err)
	}
	if got := organizedBooks(f.calls); !reflect.DeepEqual(got, []string{"b3", "b4"}) {
		t.Fatalf("resumed run organized %v, want only the books after the cursor", got)
	}
	if len(f.writeBack) != 1 || !reflect.DeepEqual(f.writeBack[0], []string{"b1", "b2", "b3", "b4"}) {
		t.Fatalf("resumed run wrote back %v, want the whole worklist", f.writeBack)
	}
}

// The checkpoint keys reach HEAD's resume intact: they overlay the (empty)
// params and HEAD's shell decodes them, and the definitions resume.
func TestSeriesNormalize_ResumePolicies(t *testing.T) {
	s := &Server{}
	if got := s.seriesNormalizeDef().ResumePolicy; got != opsregistry.ResumeRestart {
		t.Fatalf("HEAD ResumePolicy = %v, want ResumeRestart", got)
	}
	if got := tasks.CommonOf(s.seriesNormalizeNative(t7Deps{}, nil)).Resume; got != tasks.ResumeContinue {
		t.Fatalf("native Resume = %v, want ResumeContinue", got)
	}
	ck := seriesNormalizeCheckpoint{BookIDs: []string{"b1"}, Positions: map[string]int{"b1": 3}, Organized: 1}
	b, _ := json.Marshal(ck)
	var back seriesNormalizeCheckpoint
	if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back, ck) {
		t.Fatalf("round trip = %+v, %v", back, err)
	}
}

// dedup.series-merge hands the merge the authors an interrupted attempt
// checkpointed, and checkpoints the ones the merge collects before its first
// write, on both shells.
func TestSeriesMerge_CheckpointsAuthorsAndResumes(t *testing.T) {
	w := &fakeSeriesMerge{dedupCallLog: &dedupCallLog{}, res: dedup.SeriesMergeResult{MergedCount: 1}}
	env := dedupTestEnv(true, "op-s", nil)
	var saved []byte
	env.Checkpoint = func(v any) error {
		b, err := json.Marshal(v)
		saved = b
		return err
	}
	// The resumed params as HEAD sees them: the request with the checkpoint
	// overlaid.
	raw := []byte(`{"keep_id":5,"merge_ids":[6],"merge_author_ids":[3,4]}`)
	var p dedup.SeriesMergeParams
	var ck seriesMergeCheckpoint
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &ck); err != nil {
		t.Fatal(err)
	}
	if err := seriesMergeCore(context.Background(), p, ck, seriesMergeEnv{t7Env: env, Writer: w}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(w.opts.PriorAuthorIDs, []int{3, 4}) {
		t.Fatalf("PriorAuthorIDs = %v, want the checkpointed authors", w.opts.PriorAuthorIDs)
	}
	if w.opts.AuthorsCollected == nil {
		t.Fatal("the merge has no way to checkpoint its authors")
	}
	if err := w.opts.AuthorsCollected([]int{3, 4, 9}); err != nil {
		t.Fatal(err)
	}
	var back seriesMergeCheckpoint
	if err := json.Unmarshal(saved, &back); err != nil || !reflect.DeepEqual(back.AuthorIDs, []int{3, 4, 9}) {
		t.Fatalf("checkpoint = %s (%v)", saved, err)
	}

	s := &Server{}
	if got := s.seriesMergeDef().ResumePolicy; got != opsregistry.ResumeRestart {
		t.Fatalf("HEAD ResumePolicy = %v, want ResumeRestart", got)
	}
	if got := tasks.CommonOf(s.seriesMergeNative(t7Deps{}, nil)).Resume; got != tasks.ResumeContinue {
		t.Fatalf("native Resume = %v, want ResumeContinue", got)
	}
}
