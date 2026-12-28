// file: internal/plugins/maintenance/dedup_ops.go
// guid: e1f2a3b4-c5d6-7890-4567-012345678901

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	coreai "github.com/falkcorp/mediacore/integrations/ai"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/oklog/ulid/v2"
)

// aiDedupBatchKind is rule R3: the native kind of maintenance.ai-dedup-batch.
const aiDedupBatchKind tasks.Kind = "books.maintenance.ai-dedup-batch"

// maintenance.dedup-llm-review was removed 2026-09-25 (naming audit class 8).
// It called the same dedup engine RunLLMReview as dedup.llm-review, under a
// description ("author-dedup candidates") that was wrong, without
// CapLibraryWrite, and with its own ConcurrencyKey -- so the two could review
// the same candidates concurrently. Its ID is now a FormerID of
// dedup.llm-review (internal/plugins/dedup/llm_review.go), so anything that
// still sends it runs the one correctly-declared review op.

// --- ai-dedup-batch ---

// aiDedupBatchParams is the op's params and its checkpoint: the registry
// merges the checkpoint back into params when it resumes the op.
type aiDedupBatchParams struct {
	JobID string `json:"job_id,omitempty"`
}

type authorDedupSubmitFunc func(ctx context.Context, sourceID string, inputs []aitypes.AuthorDiscoveryInput) (jobID string, err error)

// t6g4AIJobLister is the one read submitAuthorDedupOnce makes of the AI
// router's job table: whether a library-wide author dedup batch is in flight.
type t6g4AIJobLister interface {
	AuthorDedupInFlight(ctx context.Context) (jobID string, err error)
}

// submitAuthorDedupOnce submits the whole-library author dedup batch unless one
// is already in flight, and checkpoints the job id. It returns the job id that
// owns the work and whether this call submitted it.
//
// "In flight" is read from the router's durable job rows, not from memory: a
// job still running at the provider, or whose apply is being retried, will
// still be applied by books' books.author_dedup_batch apply task, so paying
// for another batch would only produce a second copy of the same suggestions.
//
// It reads the in-flight listing through the lister it is handed, so the core
// can give it env.Store, and writes only through the submit it is handed (rule
// R10 item 1).
func submitAuthorDedupOnce(ctx context.Context, jobs t6g4AIJobLister, params aiDedupBatchParams,
	buildInputs func() ([]aitypes.AuthorDiscoveryInput, error), submit authorDedupSubmitFunc,
	checkpoint func(any) error,
) (string, bool, error) {
	if params.JobID != "" {
		return params.JobID, false, nil
	}
	inflight, err := jobs.AuthorDedupInFlight(ctx)
	if err != nil {
		return "", false, fmt.Errorf("list in-flight author dedup jobs: %w", err)
	}
	if inflight != "" {
		return inflight, false, nil
	}

	inputs, err := buildInputs()
	if err != nil {
		return "", false, err
	}
	if len(inputs) == 0 {
		return "", false, nil
	}
	jobID, err := submit(ctx, ulid.Make().String(), inputs)
	switch {
	case err != nil && jobID != "" && errors.Is(err, coreai.ErrSubmitUnconfirmed):
		// The router stored the job before its remote call and its poll
		// settles it: the batch is owned, not lost, so it counts as submitted.
	case err != nil:
		return jobID, false, fmt.Errorf("submit author dedup batch: %w", err)
	}
	// A failed checkpoint is not fatal: the router's job row already gates a
	// duplicate submission; the checkpoint only saves a resumed run the lookup.
	_ = checkpoint(aiDedupBatchParams{JobID: jobID})
	return jobID, true, nil
}

// aiDedupBatchResult is HEAD's result map (job_id, submitted) as a struct with
// the same JSON keys.
type aiDedupBatchResult struct {
	JobID     string `json:"job_id"`
	Submitted bool   `json:"submitted"`
}

// aiDedupBatchEnv is what the core needs from its engine (rules R2 and R10).
type aiDedupBatchEnv struct {
	t6g4Base
}

// t6g4AIBatchSubmitter is what the op needs from books' AI layer
// (*aicall.Layer): submitting the author dedup batch and reading whether one
// is in flight. It is an interface so a test can drive the op with a
// submitter that pays for nothing.
type t6g4AIBatchSubmitter interface {
	SubmitAuthorDedup(ctx context.Context, sourceID string, inputs []aitypes.AuthorDiscoveryInput) (string, error)
	AuthorDedupInFlight(ctx context.Context) (string, error)
}

// aiDedupBatchNativeParams is the native run's params: the job id HEAD's params
// carried (a resumed run's checkpoint is merged into it) and the three mode
// keys, accepted only to be refused. aiDedupBatchParams stays HEAD's params and
// checkpoint shape, so the checkpoint bytes are HEAD's.
type aiDedupBatchNativeParams struct {
	JobID string `json:"job_id,omitempty"`
	t6g4ModeKeys
}

// aiDedupBatchKind is the native shell (rule R2 item 3). HEAD has no preview for
// this definition (it submits a paid batch), so a native run refuses any mode
// but live. The checkpoint is HEAD's own struct (aiDedupBatchParams), restored
// into the params the way HEAD's registry merges it on a resume.
func (p *Plugin) aiDedupBatchKind(deps t6g4Deps, sched *tasks.Schedule) tasks.Definition {
	return tasks.Task(aiDedupBatchKind, tasks.TaskSpec[aiDedupBatchNativeParams, aiDedupBatchResult]{
		Title: "AI author dedup batch",
		Help:  "Submits authors to the OpenAI Batch API for dedup review (50% cheaper, up to 24h turnaround). Results land in the AI author review queue.",
		// The batch submission writes one ai_jobs row (SubmitAuthorDedupJob).
		// bookres has no ai_jobs constant and "operations" is the undo
		// journal only, so the nearest valid name is review_items: the AI
		// author review queue the batch's results land in. Listed under
		// "Review decisions" in the PR.
		Effects:        tasks.Writes(t6g4Res(bookres.ReviewItems)...),
		Perms:          taskkit.Scheduled(tasks.Permissions{Start: t6g4StartRequirement(), Manage: taskmanage.Requirement()}, sched),
		Resume:         tasks.ResumeContinue,
		Priority:       tasks.PriorityLow,
		ConcurrencyKey: tasks.Key("books.maintenance.ai-dedup-batch"),
		Timeout:        30 * time.Minute,
		Schedule:       sched,
		Ready:          []tasks.ReadySignal{t6g4SignalMemDB},
		Run: func(rc *tasks.RC, in aiDedupBatchNativeParams) (aiDedupBatchResult, error) {
			if err := t6g4RefuseModeKeys(rc.Kind(), in.t6g4ModeKeys); err != nil {
				return aiDedupBatchResult{}, err
			}
			if err := t6g4RequireLive(rc); err != nil {
				return aiDedupBatchResult{}, err
			}
			base, err := t6g4NativeBase(rc, deps, true)
			if err != nil {
				return aiDedupBatchResult{}, err
			}
			params := aiDedupBatchParams{JobID: in.JobID}
			var cp aiDedupBatchParams
			if ok, rerr := rc.Restore(&cp); rerr != nil {
				return aiDedupBatchResult{}, fmt.Errorf("%s: restore checkpoint: %w", rc.Kind(), rerr)
			} else if ok && params.JobID == "" {
				params.JobID = cp.JobID
			}
			return p.runAIDedupBatchCore(rc.Context(), params, aiDedupBatchEnv{t6g4Base: base})
		},
	})
}

// runAIDedupBatchCore is HEAD's body (rule R2 item 1) after the shell resolved the
// store and decoded params: it reads authors and the in-flight listing through
// env.Store and submits the batch only through env.Writer.
func (p *Plugin) runAIDedupBatchCore(ctx context.Context, params aiDedupBatchParams, env aiDedupBatchEnv) (aiDedupBatchResult, error) {
	rep := env.reporter(ctx)
	store := env.Store
	if !store.HasAIParsing() {
		return aiDedupBatchResult{}, fmt.Errorf("AI parsing is not enabled")
	}

	buildInputs := func() ([]aitypes.AuthorDiscoveryInput, error) {
		_ = rep.Log(slog.LevelInfo, "Building author list for batch AI dedup")
		allAuthors, err := store.GetAllAuthors()
		if err != nil {
			return nil, fmt.Errorf("failed to get authors: %w", err)
		}
		inputs := make([]aitypes.AuthorDiscoveryInput, 0, len(allAuthors))
		for _, author := range allAuthors {
			var sampleTitles []string
			books, bErr := store.GetBooksByAuthorIDWithRoleCore(author.ID)
			if bErr == nil {
				for j, b := range books {
					if j >= 3 {
						break
					}
					sampleTitles = append(sampleTitles, b.Title)
				}
			}
			inputs = append(inputs, aitypes.AuthorDiscoveryInput{
				ID: author.ID, Name: author.Name,
				BookCount: len(books), SampleTitles: sampleTitles,
			})
		}
		return inputs, nil
	}
	submit := func(ctx context.Context, sourceID string, inputs []aitypes.AuthorDiscoveryInput) (string, error) {
		return env.Writer.SubmitAuthorDedupJob(ctx, sourceID, inputs)
	}

	jobID, submitted, err := submitAuthorDedupOnce(ctx, store, params, buildInputs, submit, rep.Checkpoint)
	if err != nil {
		return aiDedupBatchResult{}, err
	}
	switch {
	case jobID == "":
		_ = rep.Log(slog.LevelInfo, "No authors to process")
	case submitted:
		_ = rep.Log(slog.LevelInfo, fmt.Sprintf("Submitted author dedup job %s; its results are applied to the AI review queue when the batch finishes", jobID))
	default:
		_ = rep.Log(slog.LevelInfo, fmt.Sprintf("Author dedup job %s is already in flight; not submitting another batch", jobID))
	}
	return aiDedupBatchResult{JobID: jobID, Submitted: submitted}, nil
}
