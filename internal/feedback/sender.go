// file: internal/feedback/sender.go
// guid: 5f31c018-bf35-4802-930b-2ae1ad50dc2f

package feedback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

const (
	defaultBaseURL = "https://api.github.com"
	requestTimeout = 20 * time.Second
	maxResponse    = 8 << 20
	// keepFiled is how long a filed report stays on the server.
	keepFiled = 30 * 24 * time.Hour
	// recheckAfter is the age past which even a report with no recorded attempt
	// is looked for on GitHub first: the row may come from a restored backup.
	recheckAfter = 10 * time.Minute
	idleDelay    = time.Hour
	minRetry     = 5 * time.Minute
	maxRetry     = time.Hour
	// maxLookupPages bounds the search for an already filed report.
	maxLookupPages = 10
)

var log = logger.New("feedback")

// ErrNotConfigured: the repository or its token is not set.
var ErrNotConfigured = errors.New("feedback delivery is not set up on this server")

// errNotPrivate: reports name people, so a public repository gets none.
var errNotPrivate = errors.New("the feedback repository is not private, so nothing was filed in it")

var repoRe = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

// Target is where reports are filed. The zero Target means delivery is not
// set up.
type Target struct {
	Repo  string
	Token string
}

// String keeps the token out of any log line a Target reaches.
func (t Target) String() string   { return "feedback.Target{" + t.Repo + "}" }
func (t Target) GoString() string { return t.String() }

// Config configures a Sender.
type Config struct {
	Store  database.FeedbackStore
	Target func(context.Context) (Target, error)
	// HTTPClient, BaseURL and Now are for tests.
	HTTPClient *http.Client
	BaseURL    string
	Now        func() time.Time
}

// Sender files stored reports as GitHub issues.
type Sender struct {
	cfg  Config
	wake chan struct{}
	// runMu keeps one delivery pass at a time.
	runMu sync.Mutex

	mu      sync.Mutex
	lastErr string
}

// NewSender returns a Sender; Run starts it.
func NewSender(cfg Config) *Sender {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: requestTimeout}
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Sender{cfg: cfg, wake: make(chan struct{}, 1)}
}

// Wake asks for a delivery pass now. It never blocks.
func (s *Sender) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run delivers until ctx ends: at once, on every Wake, and again after a
// failure with a growing delay.
func (s *Sender) Run(ctx context.Context) {
	retry := minRetry
	for {
		delay := idleDelay
		err := s.deliver(ctx)
		if ctx.Err() != nil {
			return
		}
		s.note(err)
		if err != nil {
			delay = retry
			retry = min(2*retry, maxRetry)
		} else {
			retry = minRetry
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-s.wake:
			t.Stop()
		case <-t.C:
		}
	}
}

// note records the outcome for Status and logs it when it changed, so a token
// that stays broken is one log line and not one per retry.
func (s *Sender) note(err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	s.mu.Lock()
	changed := msg != s.lastErr
	s.lastErr = msg
	s.mu.Unlock()
	if !changed {
		return
	}
	if err != nil {
		log.Warn("feedback reports are waiting on the server: %s", logger.SanitizeLogValue(msg))
	} else {
		log.Info("feedback delivery works again")
	}
}

// Status is what the owner is shown about delivery.
type Status struct {
	Waiting       int        `json:"waiting"`
	OldestWaiting *time.Time `json:"oldest_waiting,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
}

// Status reports what is waiting and why.
func (s *Sender) Status() (Status, error) {
	all, err := s.cfg.Store.ListFeedback()
	var st Status
	for _, r := range all {
		if r.FiledAt != nil {
			continue
		}
		st.Waiting++
		if st.OldestWaiting == nil || r.CreatedAt.Before(*st.OldestWaiting) {
			at := r.CreatedAt
			st.OldestWaiting = &at
		}
		if st.LastError == "" {
			st.LastError = r.LastError
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastErr != "" {
		st.LastError = s.lastErr
	}
	return st, err
}

// deliver files every waiting report, oldest first, and drops reports filed
// long ago. An error about one report leaves it waiting and goes on with the
// next; an error that would meet every report ends the pass.
func (s *Sender) deliver(ctx context.Context) error {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	all, listErr := s.cfg.Store.ListFeedback()
	now := s.cfg.Now()
	var waiting []database.FeedbackReport
	for _, r := range all {
		switch {
		case r.FiledAt == nil:
			waiting = append(waiting, r)
		case now.Sub(*r.FiledAt) > keepFiled:
			if err := s.cfg.Store.DeleteFeedback(r.ID); err != nil {
				return err
			}
		}
	}
	if len(waiting) == 0 {
		return listErr
	}
	slices.SortFunc(waiting, func(a, b database.FeedbackReport) int { return a.CreatedAt.Compare(b.CreatedAt) })

	t, err := s.cfg.Target(ctx)
	if err != nil {
		return fmt.Errorf("reading the feedback settings: %w", err)
	}
	if t.Repo == "" || t.Token == "" {
		return ErrNotConfigured
	}
	if !repoRe.MatchString(t.Repo) {
		return errors.New("the feedback repository setting is not in the form owner/name")
	}
	if err := s.checkPrivate(ctx, t); err != nil {
		return err
	}
	errs := []error{listErr}
	for _, r := range waiting {
		if err := s.file(ctx, t, r, now); err != nil {
			var refused *statusError
			if !errors.As(err, &refused) || refused.status != http.StatusUnprocessableEntity {
				return err
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// file makes r an issue, once. The attempt is recorded before the request, so
// after a lost answer or a crash the next pass looks for the issue first.
func (s *Sender) file(ctx context.Context, t Target, r database.FeedbackReport, now time.Time) error {
	number := 0
	var err error
	if r.Attempts > 0 || now.Sub(r.CreatedAt) > recheckAfter {
		if number, err = s.find(ctx, t, r); err != nil {
			return err
		}
	}
	if number == 0 {
		if err := s.cfg.Store.UpdateFeedback(r.ID, func(f *database.FeedbackReport) { f.Attempts++ }); err != nil {
			return err
		}
		var made struct {
			Number int `json:"number"`
		}
		err = s.call(ctx, t, http.MethodPost, "/issues", newIssue(r), http.StatusCreated, &made)
		if err == nil && made.Number == 0 {
			err = errors.New("GitHub's answer did not name the new issue")
		}
		number = made.Number
	}
	if err != nil {
		return errors.Join(err, s.cfg.Store.UpdateFeedback(r.ID, func(f *database.FeedbackReport) { f.LastError = err.Error() }))
	}
	return s.cfg.Store.UpdateFeedback(r.ID, func(f *database.FeedbackReport) {
		at := s.cfg.Now().UTC()
		f.FiledAt, f.IssueNumber, f.LastError = &at, number, ""
	})
}

func (s *Sender) checkPrivate(ctx context.Context, t Target) error {
	var repo struct {
		Private *bool `json:"private"`
	}
	if err := s.call(ctx, t, http.MethodGet, "", nil, http.StatusOK, &repo); err != nil {
		return err
	}
	if repo.Private == nil || !*repo.Private {
		return errNotPrivate
	}
	return nil
}

// find returns the number of the issue r was already filed as, or 0.
func (s *Sender) find(ctx context.Context, t Target, r database.FeedbackReport) (int, error) {
	since := r.CreatedAt.Add(-recheckAfter).UTC().Format(time.RFC3339)
	for page := 1; page <= maxLookupPages; page++ {
		var issues []struct {
			Number int    `json:"number"`
			Body   string `json:"body"`
		}
		q := "/issues?state=all&sort=created&direction=desc&per_page=100&since=" + since + "&page=" + strconv.Itoa(page)
		if err := s.call(ctx, t, http.MethodGet, q, nil, http.StatusOK, &issues); err != nil {
			return 0, err
		}
		for _, i := range issues {
			if strings.Contains(i.Body, marker(r.ID)) {
				return i.Number, nil
			}
		}
		if len(issues) < 100 {
			break
		}
	}
	return 0, nil
}

// statusError is a GitHub refusal. It carries the status and our own words
// for it: GitHub's text is not repeated into logs or pages.
type statusError struct{ status int }

func (e *statusError) Error() string {
	why := ""
	switch e.status {
	case http.StatusUnauthorized:
		why = ": the token is wrong, revoked or expired"
	case http.StatusForbidden, http.StatusTooManyRequests:
		why = ": the token may not do this, or GitHub is limiting requests"
	case http.StatusNotFound:
		why = ": there is no such repository, or the token cannot see it"
	case http.StatusGone:
		why = ": issues are turned off in the repository"
	case http.StatusUnprocessableEntity:
		why = ": the report was not accepted"
	}
	return fmt.Sprintf("GitHub answered %d%s", e.status, why)
}

// call makes one request to t's repository and decodes the answer into out.
func (s *Sender) call(ctx context.Context, t Target, method, path string, in any, want int, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.cfg.BaseURL+"/repos/"+t.Repo+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+t.Token)
	req.Header.Set("User-Agent", "audiobook-organizer")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("could not reach GitHub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		return &statusError{status: resp.StatusCode}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponse)).Decode(out); err != nil {
		return fmt.Errorf("GitHub's answer could not be read: %w", err)
	}
	return nil
}
