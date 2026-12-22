// file: internal/books/feedback_wire.go
// guid: 8bc6ad65-7196-47c3-b8fa-a07cf19241a1

package books

import (
	"context"
	"errors"
	"log/slog"

	"github.com/falkcorp/audiobook-organizer/internal/books/appconfig"
	"github.com/falkcorp/audiobook-organizer/internal/feedback"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/secrets"
)

// feedbackTarget reads where feedback reports are filed, at each call. The
// token goes from core's secret store to the sender and nowhere else: it is in
// no projection of the settings, so no route can return it.
func feedbackTarget(cfg module.ConfigAccess, log *slog.Logger) func(context.Context) (feedback.Target, error) {
	return func(ctx context.Context) (feedback.Target, error) {
		if cfg == nil {
			return feedback.Target{}, nil
		}
		var t feedback.Target
		ScheduleDeps{Config: cfg, Log: log}.read("modules.books.feedback.github_repo", &t.Repo)
		v, _, err := cfg.Secret(ctx, appconfig.FeedbackGitHubToken)
		if errors.Is(err, secrets.ErrNotSet) {
			return t, nil
		}
		if err != nil {
			return feedback.Target{}, err
		}
		t.Token = v.Reveal()
		return t, nil
	}
}
