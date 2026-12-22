// file: internal/feedback/feedback.go
// guid: 90cee994-696c-42df-8978-63b74a3e4e8f

// Package feedback delivers what people write in the app's feedback form to
// the owner, as issues in a private GitHub repository.
//
// A report is stored before anyone is told it was received, and the Sender
// files stored reports from there. A report that cannot be filed (no
// repository set up, a refused token, GitHub down) waits and is retried; it is
// never dropped.
//
// The audiobook-organizer repository is public and reports name people, so the
// Sender asks GitHub whether the target repository is private before it files
// anything, and files nothing in one that is not.
package feedback

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Limits on one report and on one person's reports.
const (
	MaxMessageRunes = 5000
	maxPageRunes    = 500
	maxAgentRunes   = 300
	maxClientID     = 100
	// MaxPerHour bounds what one account can send in an hour.
	MaxPerHour = 20
)

// Kinds are the report kinds the form offers, with their issue title prefix
// and label (each label is one GitHub creates in every new repository).
var kinds = map[string]struct{ title, label string }{
	"problem":  {"Problem", "bug"},
	"idea":     {"Idea", "enhancement"},
	"question": {"Question", "question"},
}

// Errors NewReport returns for input the person can fix.
var (
	ErrKind     = errors.New("kind must be problem, idea or question")
	ErrEmpty    = errors.New("write a message first")
	ErrTooLong  = fmt.Errorf("the message is longer than %d characters", MaxMessageRunes)
	ErrClientID = errors.New("client_id is required")
)

// Input is one submission of the form.
type Input struct {
	// ClientID names one draft: sending the same draft again is the same report.
	ClientID string
	Kind     string
	Message  string
	Page     string

	UserID, Username, UserAgent, AppVersion string
}

// NewReport validates in and builds the report to store. Its ID is a hash of
// who sent which draft with which text, so a send repeated after a lost answer
// maps to the stored report, and an edited draft does not.
func NewReport(in Input, now time.Time) (database.FeedbackReport, error) {
	msg := strings.TrimSpace(clean(in.Message))
	switch {
	case in.ClientID == "" || len(in.ClientID) > maxClientID:
		return database.FeedbackReport{}, ErrClientID
	case kinds[in.Kind].title == "":
		return database.FeedbackReport{}, ErrKind
	case msg == "":
		return database.FeedbackReport{}, ErrEmpty
	case utf8.RuneCountInString(msg) > MaxMessageRunes:
		return database.FeedbackReport{}, ErrTooLong
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{in.UserID, in.ClientID, in.Kind, msg}, "\x00")))
	return database.FeedbackReport{
		ID:         hex.EncodeToString(sum[:16]),
		UserID:     in.UserID,
		Username:   in.Username,
		Kind:       in.Kind,
		Message:    msg,
		Page:       oneLine(in.Page, maxPageRunes),
		UserAgent:  oneLine(in.UserAgent, maxAgentRunes),
		AppVersion: in.AppVersion,
		CreatedAt:  now.UTC(),
	}, nil
}

// clean drops control and invisible formatting characters except newline and
// tab, and normalises line ends.
func clean(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		// Zero-width joiners stay: emoji and several scripts need them.
		if unicode.IsControl(r) || (unicode.Is(unicode.Cf, r) && r != '\u200d' && r != '\u200c') {
			return -1
		}
		return r
	}, s)
}

func oneLine(s string, limit int) string {
	return truncate(strings.Join(strings.Fields(clean(s)), " "), limit)
}

func truncate(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit-1]) + "…"
}

// issue is what a report is filed as.
type issue struct {
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	Labels []string `json:"labels"`
}

// marker finds a report's issue again when the answer to a send was lost.
func marker(id string) string { return "<!-- feedback-id: " + id + " -->" }

func newIssue(r database.FeedbackReport) issue {
	k := kinds[r.Kind]
	first, _, _ := strings.Cut(r.Message, "\n")
	var b strings.Builder
	for line := range strings.SplitSeq(r.Message, "\n") {
		b.WriteString("> " + literal(line) + "\n")
	}
	b.WriteString("\n| | |\n| --- | --- |\n")
	row := func(name, value string) {
		if value != "" {
			b.WriteString("| " + name + " | " + literal(value) + " |\n")
		}
	}
	row("From", r.Username)
	row("Sent", r.CreatedAt.UTC().Format("2006-01-02 15:04 UTC"))
	row("Page", r.Page)
	row("App version", r.AppVersion)
	row("Browser", r.UserAgent)
	b.WriteString("\n" + marker(r.ID) + "\n")
	return issue{
		Title:  k.title + ": " + oneLine(first, 100),
		Body:   b.String(),
		Labels: []string{k.label},
	}
}

// markdownPunct is the ASCII punctuation Markdown gives a meaning to.
const markdownPunct = "\\`*_{}[]()+-.!|~#=:"

// literal renders one line of someone else's text so that GitHub shows it as
// typed: no formatting, HTML, images or tables, and no "@name" or "#12" that
// would notify a person or link an unrelated issue.
func literal(line string) string {
	var b strings.Builder
	// Leading spaces would start a code block, where the escapes below show.
	line = strings.ReplaceAll(line, "\t", "    ")
	text := strings.TrimLeft(line, " ")
	b.WriteString(strings.Repeat("&nbsp;", len(line)-len(text)))
	for _, r := range text {
		switch {
		case r == '@' || r == '#':
			b.WriteString("\\" + string(r) + "\u200c")
		case r < utf8.RuneSelf && strings.ContainsRune(markdownPunct, r):
			b.WriteString("\\" + string(r))
		default:
			b.WriteString(html.EscapeString(string(r)))
		}
	}
	return b.String()
}
