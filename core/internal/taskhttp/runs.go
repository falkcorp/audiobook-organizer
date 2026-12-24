// file: core/internal/taskhttp/runs.go
// guid: 93050ea4-1336-4705-9ea2-58295da8fafc

package taskhttp

import (
	"bufio"
	"context"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/tasks"
)

// planRowPrefix prefixes the stored ID of a Fixer plan row (the executor
// stores Row.ID as "plan:"+ID, since ReplaceRows replaces by prefix). The API
// names a row by the definition's Row.ID, which is what approve takes.
const planRowPrefix = "plan:"

// runID is the {id} path value.
func runID(r *http.Request) tasks.RunID { return tasks.RunID(strings.TrimSpace(r.PathValue("id"))) }

// viewable reads run id as the caller: ErrRunNotFound for a run it may not
// view, so a View-gated run is indistinguishable from a missing one.
func (s *Server) viewable(r *http.Request) (tasks.RunView, error) {
	return s.d.Client.Get(r.Context(), runID(r))
}

// listRuns: GET /runs?kind=&state=&parent=&since=&after=&limit=. next_after,
// when present, is the cursor for the next page.
func (s *Server) listRuns(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	kinds, bad := kindParams(r)
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	states, bad := stateParams(r)
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	since, bad := timeParam(r, "since")
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	limit, bad := limitParam(r)
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	q := tasks.RunQuery{Kinds: kinds,
		States: states, Parent: tasks.RunID(r.URL.Query().Get("parent")), Since: since,
		After: tasks.RunID(r.URL.Query().Get("after")), Limit: limit}
	out := make([]runDTO, 0, limit)
	for v, err := range s.d.Client.Runs(r.Context(), q) {
		if err != nil {
			s.fail(w, r, err)
			return
		}
		out = append(out, s.runView(r.Context(), p, v))
		if len(out) == limit {
			break
		}
	}
	body := map[string]any{"runs": out}
	if len(out) == limit {
		body["next_after"] = out[len(out)-1].ID
	}
	s.writeJSON(w, http.StatusOK, body)
}

// getRun: GET /runs/{id}.
func (s *Server) getRun(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	v, err := s.viewable(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusOK, s.runView(r.Context(), p, v))
}

// rowDTO is one Fixer plan row. Inputs and State are the definition's own
// bookkeeping and are not served.
type rowDTO struct {
	ID        string            `json:"id"`
	Subjects  []subjectDTO      `json:"subjects,omitempty"`
	Title     string            `json:"title,omitempty"`
	Current   map[string]string `json:"current,omitempty"`
	Proposed  map[string]string `json:"proposed,omitempty"`
	Reason    string            `json:"reason,omitempty"`
	Risk      string            `json:"risk,omitempty"`
	Class     string            `json:"class,omitempty"`
	Evidence  []string          `json:"evidence,omitempty"`
	Hold      string            `json:"hold,omitempty"`
	Retry     bool              `json:"retry,omitempty"`
	OwnerOnly bool              `json:"owner_only,omitempty"`
}

type subjectDTO struct {
	Module string `json:"module"`
	Kind   string `json:"kind"`
	ID     string `json:"id"`
}

func riskName(r tasks.Risk) string {
	switch r {
	case tasks.RiskLow:
		return "low"
	case tasks.RiskMedium:
		return "medium"
	case tasks.RiskHigh:
		return "high"
	}
	return ""
}

// listRows: GET /runs/{id}/rows?after=&limit=: the plan rows of a Fixer plan
// run, in row-ID order, named by Row.ID. after is the last ID read. Each row's text passes
// tasks.RedactRow with the caller's checker.
func (s *Server) listRows(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	limit, bad := limitParam(r)
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	v, err := s.viewable(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	after := r.URL.Query().Get("after")
	rows := make([]rowDTO, 0, min(limit, 64))
	more := false
	for row, err := range s.d.Runs.Rows(r.Context(), v.ID) {
		if err != nil {
			s.fail(w, r, err)
			return
		}
		id, ok := strings.CutPrefix(row.ID, planRowPrefix)
		if !ok || (after != "" && id <= after) {
			continue
		}
		if len(rows) == limit {
			more = true
			break
		}
		row = tasks.RedactRow(p.Perms, row)
		d := rowDTO{
			ID: id, Title: row.Title, Current: row.Current, Proposed: row.Proposed, Reason: row.Reason, Risk: riskName(row.Risk),
			Class: row.Class, Evidence: row.Evidence, Hold: row.Hold, Retry: row.Retry, OwnerOnly: row.OwnerOnly,
		}
		for _, sub := range row.Subjects {
			d.Subjects = append(d.Subjects, subjectDTO{Module: sub.Module, Kind: sub.Kind, ID: sub.ID})
		}
		rows = append(rows, d)
	}
	body := map[string]any{"rows": rows}
	if more {
		body["next_after"] = rows[len(rows)-1].ID
	}
	s.writeJSON(w, http.StatusOK, body)
}

// itemDTO is one failed or skipped item.
type itemDTO struct {
	Key     string `json:"key"`
	Outcome string `json:"outcome"`
	Error   string `json:"error,omitempty"`
	Chunk   int    `json:"chunk,omitempty"`
}

// listItems: GET /runs/{id}/items?outcome=&after=&limit=. outcome is a
// prefix ("skipped" matches every skipped:<reason>); after is the last key.
// An item's error passes tasks.RedactRunError; its key is an id.
func (s *Server) listItems(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	limit, bad := limitParam(r)
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	v, err := s.viewable(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	q := tasks.PageQuery{Page: tasks.PageItems, After: r.URL.Query().Get("after"), Limit: limit + 1, Outcome: r.URL.Query().Get("outcome")}
	items := make([]itemDTO, 0, min(limit, 64))
	var last string
	more := false
	for e, err := range s.d.Runs.Pages(r.Context(), v.ID, q) {
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if len(items) == limit {
			more = true
			break
		}
		items = append(items, itemDTO{Key: e.Item.Key, Outcome: e.Item.Outcome, Error: tasks.RedactRunError(p.Perms, e.Item.Error), Chunk: e.Item.Chunk})
		last = e.Key
	}
	body := map[string]any{"items": items}
	if more {
		body["next_after"] = last
	}
	s.writeJSON(w, http.StatusOK, body)
}

// getLog: GET /runs/{id}/log?limit= or ?tail=. Client.Log applies the
// definition's View rule, and each line passes tasks.RedactLogAppended with the
// caller's checker, the same function core.task.log-appended.v1 carries as its
// Redact, so REST and the stream agree (COR2-2). limit= is the first limit
// lines. tail= (1..1000, not with limit=) is the last tail lines: the log is
// read through to its end, keeping only the last tail, which is what a page
// watching a running scan and a failed run's detail want.
func (s *Server) getLog(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	if r.URL.Query().Has("tail") {
		s.getLogTail(w, r, p)
		return
	}
	limit, bad := limitParam(r)
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	lines := make([]tasks.LogAppended, 0, min(limit, 64))
	for l, err := range s.d.Client.Log(r.Context(), runID(r), tasks.PageQuery{Page: tasks.PageLog, Limit: limit}) {
		if err != nil {
			s.fail(w, r, err)
			return
		}
		lines = append(lines, tasks.RedactLogAppended(p.Perms, tasks.NewLogAppended(runID(r), l)))
		if len(lines) == limit {
			break
		}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"lines": lines})
}

// getLogTail serves ?tail=: the last n lines, oldest first.
func (s *Server) getLogTail(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	if r.URL.Query().Has("limit") {
		s.write(w, r, invalid(fieldError{Field: "/query/tail", Code: "conflict", Message: "tail and limit cannot be used together"}))
		return
	}
	n, err := strconv.Atoi(r.URL.Query().Get("tail"))
	if err != nil || n < 1 || n > maxLimit {
		s.write(w, r, invalid(fieldError{Field: "/query/tail", Code: "out_of_range", Message: "must be a whole number from 1 to " + strconv.Itoa(maxLimit)}))
		return
	}
	v, err := s.viewable(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	ring := make([]tasks.LogLine, n)
	count := 0
	if err := s.eachLogLine(r.Context(), v.ID, func(l tasks.LogLine) error {
		ring[count%n] = l
		count++
		return nil
	}); err != nil {
		s.fail(w, r, err)
		return
	}
	kept := min(count, n)
	lines := make([]tasks.LogAppended, 0, kept)
	for i := count - kept; i < count; i++ {
		lines = append(lines, tasks.RedactLogAppended(p.Perms, tasks.NewLogAppended(v.ID, ring[i%n])))
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"lines": lines, "total": count})
}

// downloadLog: GET /runs/{id}/log/download: the whole log as a text
// attachment, one line per log line ("<RFC 3339 time> <LEVEL> <message>", then
// the fields as k="v" pairs in key order), each redacted as GET /log redacts
// it. It replaces HEAD's GET /api/v1/operations/v2/:id/logs/download. The body
// is plain text, not a .gz file: the perimeter's compression stage (05-http-api
// §4.2 stage 9) gzips it on the wire for a client that accepts it, and the
// browser saves the log readable. The download manager reads it as it
// streams, so the page never holds the whole log.
func (s *Server) downloadLog(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	v, err := s.viewable(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename="+strconv.Quote("run-"+string(v.ID)+".log"))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	bw := bufio.NewWriterSize(w, 64<<10)
	var line []byte
	err = s.eachLogLine(r.Context(), v.ID, func(l tasks.LogLine) error {
		la := tasks.RedactLogAppended(p.Perms, tasks.NewLogAppended(v.ID, l))
		line = la.At.UTC().AppendFormat(line[:0], time.RFC3339Nano)
		line = append(line, ' ')
		line = append(line, strings.ToUpper(la.Level)...)
		line = append(line, ' ')
		line = append(line, la.Message...)
		for _, k := range slices.Sorted(maps.Keys(la.Fields)) {
			line = append(line, ' ')
			line = append(line, k...)
			line = append(line, '=')
			line = strconv.AppendQuote(line, la.Fields[k])
		}
		line = append(line, '\n')
		_, err := bw.Write(line)
		return err
	})
	if err == nil {
		err = bw.Flush()
	}
	if err != nil {
		// The status is sent; a cut-short body is all a client can be told.
		s.log.Debug("taskhttp: log download cut short", "run", v.ID, "err", err)
	}
}

// logPage is how many lines one store read of eachLogLine asks for: the
// store's own page cap.
const logPage = 1000

// eachLogLine calls fn for every line of run id's log, in order, reading it a
// page at a time by the store's keyset cursor. The caller must already have
// proved the run viewable (Client.Get): RunReader applies no View rule.
func (s *Server) eachLogLine(ctx context.Context, id tasks.RunID, fn func(tasks.LogLine) error) error {
	after := ""
	for {
		n := 0
		for e, err := range s.d.Runs.Pages(ctx, id, tasks.PageQuery{Page: tasks.PageLog, After: after, Limit: logPage}) {
			if err != nil {
				return err
			}
			if err := fn(e.Log); err != nil {
				return err
			}
			after = e.Key
			n++
		}
		if n < logPage {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// getCounts: GET /counts (core:tasks.view): the runs by state that the caller
// may view. The total is the sum of the same census, never a separate count.
func (s *Server) getCounts(w http.ResponseWriter, r *http.Request, _ *auth.Principal) {
	c, err := s.d.Counts(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	counts := make(map[string]int64, len(c))
	var total int64
	for st, n := range c {
		counts[string(st)] = n
		total += n
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"counts": counts, "total": total})
}

// getTimeline: GET /timeline?kind=&state=&from=&to=&limit= (core:tasks.view;
// Client.Timeline filters by each definition's View).
func (s *Server) getTimeline(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	kinds, bad := kindParams(r)
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	states, bad := stateParams(r)
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	from, bad := timeParam(r, "from")
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	to, bad := timeParam(r, "to")
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	limit, bad := limitParam(r)
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	vs, err := s.d.Client.Timeline(r.Context(), tasks.TimelineQuery{Kinds: kinds, States: states, From: from, To: to, Limit: limit})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"runs": s.runViews(r.Context(), p, vs)})
}

// pauseDTO is the operator pause marker.
type pauseDTO struct {
	Paused bool      `json:"paused"`
	Reason string    `json:"reason,omitempty"`
	By     *actorDTO `json:"by,omitempty"`
	At     time.Time `json:"at,omitzero"`
}

func (s *Server) pauseState(w http.ResponseWriter, r *http.Request, status int) {
	pa, paused, err := s.d.Client.PauseState(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	d := pauseDTO{Paused: paused}
	if paused {
		by := actorView(pa.By)
		d.Reason, d.By, d.At = pa.Reason, &by, pa.At
	}
	s.writeJSON(w, status, d)
}

// getPause: GET /pause (core:tasks.view).
func (s *Server) getPause(w http.ResponseWriter, r *http.Request, _ *auth.Principal) {
	s.pauseState(w, r, http.StatusOK)
}

// maxPauseReason bounds the free text of a pause.
const maxPauseReason = 512

// pause: POST /pause {"reason": "..."} (core:tasks.manage).
func (s *Server) pause(w http.ResponseWriter, r *http.Request, _ *auth.Principal) {
	raw, bad := readBody(w, r)
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	var b struct {
		Reason string `json:"reason"`
	}
	if bad := decodeStrict(raw, &b); bad != nil {
		s.write(w, r, *bad)
		return
	}
	if len(b.Reason) > maxPauseReason {
		s.write(w, r, invalid(fieldError{Field: "/body/reason", Code: "too_long", Message: "must be at most 512 bytes"}))
		return
	}
	if err := s.d.Client.Pause(r.Context(), b.Reason); err != nil {
		s.fail(w, r, err)
		return
	}
	s.pauseState(w, r, http.StatusOK)
}

// unpause: POST /unpause (core:tasks.manage).
func (s *Server) unpause(w http.ResponseWriter, r *http.Request, _ *auth.Principal) {
	if err := s.d.Client.Unpause(r.Context()); err != nil {
		s.fail(w, r, err)
		return
	}
	s.pauseState(w, r, http.StatusOK)
}
