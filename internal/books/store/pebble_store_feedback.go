// file: internal/books/store/pebble_store_feedback.go
// guid: 90d9a588-c641-4221-8dbc-cb0740c23ce6

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

// feedbackPrefix keys a report a person sent with the feedback button:
// feedback:<id> -> FeedbackReport.
const feedbackPrefix = "feedback:"

// ErrFeedbackNotFound is UpdateFeedback's answer for an id with no report.
var ErrFeedbackNotFound = errors.New("feedback report not found")

// FeedbackReport is one report and how far its delivery got. It is written
// before the person is told it was received, so a report survives a delivery
// that fails, a restart, and a server with no delivery set up yet.
type FeedbackReport struct {
	ID         string    `json:"id"`
	UserID     string    `json:"user_id"`
	Username   string    `json:"username"`
	Kind       string    `json:"kind"`
	Message    string    `json:"message"`
	Page       string    `json:"page,omitempty"`
	UserAgent  string    `json:"user_agent,omitempty"`
	AppVersion string    `json:"app_version,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	// Attempts counts the sends begun. It is written before the request goes
	// out, so a report with one may already be filed although FiledAt is unset.
	Attempts  int    `json:"attempts,omitempty"`
	LastError string `json:"last_error,omitempty"`
	// FiledAt and IssueNumber are set once the issue exists.
	FiledAt     *time.Time `json:"filed_at,omitempty"`
	IssueNumber int        `json:"issue_number,omitempty"`
}

// FeedbackStore is the capability behind the feedback button. Not part of
// Store; resolve it with AsCapability.
type FeedbackStore interface {
	// CreateFeedback stores rec unless its ID is already stored, and reports
	// whether it wrote. A repeated send of one report is therefore one report.
	CreateFeedback(rec FeedbackReport) (created bool, err error)
	// UpdateFeedback applies fn to the stored report.
	UpdateFeedback(id string, fn func(*FeedbackReport)) error
	// ListFeedback returns every report in key order. A row that does not
	// decode is an error, not a silent gap.
	ListFeedback() ([]FeedbackReport, error)
	// DeleteFeedback removes a report; a missing one is not an error.
	DeleteFeedback(id string) error
}

var _ FeedbackStore = (*PebbleStore)(nil)

// CreateFeedback implements FeedbackStore.
func (p *PebbleStore) CreateFeedback(rec FeedbackReport) (bool, error) {
	if rec.ID == "" {
		return false, errors.New("feedback report needs an id")
	}
	p.feedbackMu.Lock()
	defer p.feedbackMu.Unlock()
	old, err := p.getFeedback(rec.ID)
	if err != nil || old != nil {
		return false, err
	}
	return true, p.putFeedback(rec)
}

// UpdateFeedback implements FeedbackStore.
func (p *PebbleStore) UpdateFeedback(id string, fn func(*FeedbackReport)) error {
	p.feedbackMu.Lock()
	defer p.feedbackMu.Unlock()
	rec, err := p.getFeedback(id)
	if err != nil {
		return err
	}
	if rec == nil {
		return ErrFeedbackNotFound
	}
	fn(rec)
	rec.ID = id
	return p.putFeedback(*rec)
}

// ListFeedback implements FeedbackStore.
func (p *PebbleStore) ListFeedback() ([]FeedbackReport, error) {
	iter, err := p.db.NewIter(&pebble.IterOptions{
		LowerBound: []byte(feedbackPrefix),
		UpperBound: []byte(feedbackPrefix + "~"),
	})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var out []FeedbackReport
	var bad error
	for iter.First(); iter.Valid(); iter.Next() {
		var rec FeedbackReport
		if err := json.Unmarshal(iter.Value(), &rec); err != nil {
			bad = errors.Join(bad, fmt.Errorf("%s: %w", iter.Key(), err))
			continue
		}
		out = append(out, rec)
	}
	return out, errors.Join(bad, iter.Error())
}

// DeleteFeedback implements FeedbackStore.
func (p *PebbleStore) DeleteFeedback(id string) error {
	if id == "" {
		return nil
	}
	p.feedbackMu.Lock()
	defer p.feedbackMu.Unlock()
	return p.db.Delete([]byte(feedbackPrefix+id), pebble.Sync)
}

func (p *PebbleStore) getFeedback(id string) (*FeedbackReport, error) {
	v, closer, err := p.db.Get([]byte(feedbackPrefix + id))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	var rec FeedbackReport
	if err := json.Unmarshal(v, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (p *PebbleStore) putFeedback(rec FeedbackReport) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return p.db.Set([]byte(feedbackPrefix+rec.ID), data, pebble.Sync)
}
