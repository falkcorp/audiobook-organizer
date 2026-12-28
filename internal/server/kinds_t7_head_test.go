// file: internal/server/kinds_t7_head_test.go
// guid: f7df44e4-f08e-421a-938e-19fe27c82e65

package server

import (
	"context"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

// t7HeadEnv fills the env from HEAD's Reporter.
func t7HeadEnv(rep opsregistry.Reporter, live bool) t7Env {
	return t7Env{
		Live: live,
		Log: func(level slog.Level, msg string, attrs ...slog.Attr) {
			_ = rep.Log(level, msg, attrs...)
		},
		Progress: func(current, total int, msg string) {
			_ = rep.UpdateProgress(current, total, msg)
		},
		// Closures, not method values: a method value on a nil Reporter panics when
		// it is taken, and HEAD's bodies (and their tests) run with a nil reporter
		// until the first call that needs one.
		Canceled:  func() bool { return rep.IsCanceled() },
		OpID:      taskkit.OpID(rep),
		SetResult: func(v any) error { return headops.ReporterSetResult(rep, v) },
		Items:     t7HeadItems(rep),
		Touch:     func() { taskkit.TouchLiveness(rep) },
	}
}

// t7HeadCheckpointing adds the reporter's Checkpoint to a HEAD env. Only the
// shells whose cores checkpoint call it: HEAD's cores write the remaining work,
// which HEAD's resume overlays onto the params, and never read it back. It is
// not part of t7HeadEnv because internal/arch's old TestResumeRestartDefsCheckpoint
// reads a def whose Run can reach a Checkpoint call as one that resumes, and the
// restart-by-design defs (listed in restartWithoutCheckpoint) must not. HEAD has
// five checkpointing defs: this serves four (library.scan, batch-apply-cached,
// bulk-write-back, candidate-fetch). The fifth, catalog.harvest-authors, sets
// env.Checkpoint itself in its shell, because what it saves is HEAD's params.
func t7HeadCheckpointing(e t7Env, rep opsregistry.Reporter) t7Env {
	e.Checkpoint = func(state any) error { return rep.Checkpoint(state) }
	return e
}

// t7HeadErrMode maps the pool's error mode onto registry.RunItems's.
func t7HeadErrMode(o t7ItemsOptions) opsregistry.ErrMode {
	if o.CollectErrors {
		return opsregistry.ErrModeCollect
	}
	return opsregistry.ErrModeFail
}

// t7HeadItems is HEAD's pool: registry.RunItems over the indexes.
func t7HeadItems(rep opsregistry.Reporter) t7ItemsFunc {
	return func(ctx context.Context, n int, o t7ItemsOptions, fn func(ctx context.Context, i int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		lbl := o.Label
		if lbl == nil {
			lbl = o.PureLabel
		}
		return opsregistry.RunItems(ctx, rep, idx, func(ctx context.Context, i int) error {
			return fn(ctx, i)
		}, opsregistry.RunItemsOptions{
			Concurrency:       o.Concurrency,
			PerItemTimeout:    o.ItemTimeout,
			ErrMode:           t7HeadErrMode(o),
			ProgressOffset:    o.ProgressBase,
			ProgressTotal:     o.ProgressTotal,
			ResumeFrom:        o.ResumeFrom,
			CheckpointEvery:   o.CheckpointEvery,
			CheckpointFn:      o.CheckpointFn,
			CheckpointStateFn: o.CheckpointState,
			Label:             lbl,
		})
	}
}

// t7HeadMetadataStandDown is HEAD's acquire for the metadata-applying ops:
// headops.HoldScanStandDown over the server's scan gate, keyed by the run's
// own id and renewed on every progress stamp.
func (s *Server) t7HeadMetadataStandDown(rep opsregistry.Reporter) t7StandDown {
	return func(ctx context.Context, reason string) (t7Hold, error) {
		hold, err := s.holdMetadataScanStandDown(ctx, rep, reason)
		if err != nil {
			return t7Hold{}, err
		}
		return t7Hold{
			Ctx: hold.Context(),
			Progress: func(current, total int, msg string) {
				_ = hold.Reporter().UpdateProgress(current, total, msg)
			},
			Check:  headops.ScanStandDownCheckpoint,
			Renew:  hold.Beat,
			Finish: hold.Finish,
		}, nil
	}
}

// t7HeadAuthorStandDown is HEAD's stand-down for the author ops: the scan gate's
// hold keyed by the run's op id (holdAuthorMergeStandDown), renewed through the
// gate. It refuses a run with no op id, before any write.
func (s *Server) t7HeadAuthorStandDown(opID string) t7StandDown {
	return func(ctx context.Context, reason string) (t7Hold, error) {
		release, err := s.holdAuthorMergeStandDown(ctx, opID, reason)
		if err != nil {
			return t7Hold{}, err
		}
		return t7Hold{
			Renew:  func() bool { return s.scanGate().RenewScanStandDown(opID) },
			Finish: func(runErr error) error { release(); return runErr },
		}, nil
	}
}
