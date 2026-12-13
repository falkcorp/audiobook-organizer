// file: internal/books/cutover/registered_reach_eval_test.go
// guid: 9d4b7e21-5a63-4c18-b0f7-2e8c1a6d3f95

package cutover_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime/pprof"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover"
	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/kindrename"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/storage"
)

// The reach oracle on the registered path (F4-08 B10f).
//
// It replaces the F4-07 oracle's hand evaluator (reach_eval_test.go, a test-local
// copy of core's Compile, Has and Satisfies). Nothing here evaluates a
// requirement. Every cell is the status the flipped build answers: stage 12 binds
// the real principal, httpapi.Authorize (stage 13) decides, and the verdict is the
// harness's Verdict() letter for that answer, compared with the letter R0 recorded
// for the same route and principal (internal/books/rbacreach/verdicts.json).
//
// A cell where the flip admits and R0 refused is a widening and fails the test
// with no way to list it, with one exception: a retired stub that answers 410 Gone
// to every caller (registeredRetiredRotate). Its letter A is the stub's 410, not
// reach: nothing behind it runs. checkDiffs refuses a table row that lists any
// other R0-D, flip-A cell. A cell where the flip refuses and R0 admitted is a
// narrowing: it must be on a named row of registeredNarrowings with the exact
// number of cells the row claims, so a change in either direction fails.
//
// What it sends is the recorder's request (record_r0_reach.py): probe_path with
// the dummy id, an empty JSON object for POST, PUT and PATCH, the config PUTs'
// refused bodies, one invite token per principal, and the session-killing route
// last with a fresh sign-in after it. A canary before and after each principal's
// pass proves the credential stood throughout, so a dead session cannot read D on
// every route and hide a widening.
//
// It does not use Registered.Do: Do reads the answer through a plain recorder, which
// blocks on an admitted event-stream route until the request ends. probeOnce takes
// the status at the first write instead and cancels the request.

// ---- R0's recording ----

type r0Route struct {
	Method    string `json:"method"`
	Path      string `json:"path"`
	ProbePath string `json:"probe_path"`
	ABSOnly   bool   `json:"abs_only"`
	Verdict   string `json:"verdict"`
	Status    []int  `json:"status"`
}

func (r r0Route) key() string { return r.Method + " " + r.Path }

type r0Recording struct {
	Principals []string       `json:"principals"`
	Routes     []r0Route      `json:"routes"`
	Canary     map[string]int `json:"canary"`
	Tasks      []r0Task       `json:"tasks"`
	Approvals  []r0Approval   `json:"approvals"`
}

// r0Task is R0's recording of one task definition's start (POST
// /api/v3/ops/defs/:id/runs with an empty parameter list) as every principal but the
// auth-disabled one.
type r0Task struct {
	ID      string `json:"id"`
	Verdict string `json:"verdict"`
	Status  []int  `json:"status"`
}

// r0Approval is R0's recording of approving one run awaiting a decision. The
// letter N is a probe that never reached the approver check and carries no reach
// information.
type r0Approval struct {
	RunID   string         `json:"run_id"`
	Run     map[string]any `json:"run"`
	Verdict string         `json:"verdict"`
	Status  []int          `json:"status"`
}

func loadR0Recording(t testing.TB) r0Recording {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "internal/books/rbacreach", "verdicts.json"))
	if err != nil {
		t.Fatalf("the recorded R0 answers: %v", err)
	}
	var r r0Recording
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("verdicts.json: %v", err)
	}
	for _, rt := range r.Routes {
		if len(rt.Verdict) != len(r.Principals) {
			t.Fatalf("%s: %d letters for %d principals", rt.key(), len(rt.Verdict), len(r.Principals))
		}
	}
	for _, tk := range r.Tasks {
		if len(tk.Verdict) != len(r.Principals)-1 {
			t.Fatalf("task %s: %d letters, want one per principal but the auth-disabled one (%d)", tk.ID, len(tk.Verdict), len(r.Principals)-1)
		}
	}
	if len(r.Principals) == 0 || r.Principals[len(r.Principals)-1] != Authoff {
		t.Fatalf("the recording's last principal is not %q: the task letters would pair with the wrong principals", Authoff)
	}
	return r
}

// ---- the recorder's requests ----

const (
	invitePath = "/api/v1/auth/invite/:token"
	acceptPath = "/api/v1/auth/accept-invite"
	logoutPath = "/api/v1/auth/logout"
)

// probeBody is record_r0_reach.py probe_body: an empty object for a writing method,
// and for the two routes that would write the stored config on an empty body, one
// their handlers refuse with a 400 before any write.
func probeBody(method, path string) any {
	switch method + " " + path {
	case "PUT /api/v1/config":
		return map[string]any{"r2reach_probe": true}
	case "PUT /api/v1/maintenance-window/config":
		return map[string]any{"window_start": -1}
	}
	if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
		return map[string]any{}
	}
	return nil
}

var tokenSlug = regexp.MustCompile(`[^A-Za-z0-9]+`)

// probeRequest is probe_request: the path with the dummy id, the body, and for the
// two public invite routes a token of the principal's own (core bounds them per
// token).
func probeRequest(method string, r r0Route, principal string) (string, any) {
	tok := "r2reach-missing-" + tokenSlug.ReplaceAllString(principal, "-")
	switch r.key() {
	case "GET " + invitePath:
		return strings.Replace(probePath(r.Path), "r2reach-missing", tok, 1), nil
	case "POST " + acceptPath:
		return probePath(r.Path), map[string]any{"token": tok}
	}
	return probePath(r.Path), probeBody(method, r.Path)
}

// ---- sending one request ----

// errClientGone is what a firstWrite answers a write once its request has been
// cancelled: the answer a real connection gives a handler whose client went
// away, and the signal net/http handlers (promhttp's encoder among them) stop on.
var errClientGone = errors.New("the client went away: the request was cancelled")

// firstWrite is a response writer that signals the first status written, so a
// caller can read the status line of a response whose body never ends.
//
// It also behaves like the connection it stands in for. A recorder accepts every
// write whatever became of the request, so a handler that streams or encodes a
// large body would run to the end after the probe cancelled it, however long
// that takes (GET /metrics is a 14 MB body encoded by promhttp, which never
// looks at the request's context: seconds when idle, minutes on a starved
// CI runner under -race). A real connection fails the write instead, and every
// handler that stops on a write error stops there. So once ctx is done,
// Write and WriteString return errClientGone and write nothing.
type firstWrite struct {
	*httptest.ResponseRecorder
	ctx  context.Context
	got  chan struct{}
	once sync.Once
}

// WriteHeader signals the status, except for a problem document. Every writer of
// one in this codebase (core/httpapi writeJSON, httpmw plainProblem, auth
// writeUnavailable, confighttp's writeJSON, libraryhttp's write) sends its body in
// exactly one Write after WriteHeader, and resultOf reads that body's code to tell
// stage 13's refusal from an admission. Signalling at WriteHeader would start the
// afterStatus timer before the body is written: a handler that stalls longer than
// afterStatus between the two would be cancelled, its body Write would fail with
// errClientGone, and the recorder would hold a problem status with no body. So the
// body's Write signals instead. A problem header followed by no body at all still
// ends: the handler returns and serveProbe sees it done.
func (w *firstWrite) WriteHeader(code int) {
	w.ResponseRecorder.WriteHeader(code)
	if strings.HasPrefix(w.ResponseRecorder.Header().Get("Content-Type"), "application/problem+json") {
		return
	}
	w.once.Do(func() { close(w.got) })
}

func (w *firstWrite) Write(p []byte) (int, error) {
	if w.ctx.Err() != nil {
		return 0, errClientGone
	}
	n, err := w.ResponseRecorder.Write(p)
	w.once.Do(func() { close(w.got) })
	return n, err
}

// WriteString is io.StringWriter. ResponseRecorder has its own, which the
// embedding would otherwise promote: it would skip both the cancelled-request
// failure above and the first-write signal, and gin's writer and every
// io.WriteString caller reach it.
func (w *firstWrite) WriteString(s string) (int, error) {
	if w.ctx.Err() != nil {
		return 0, errClientGone
	}
	n, err := w.ResponseRecorder.WriteString(s)
	w.once.Do(func() { close(w.got) })
	return n, err
}

// Flush marks the response started even when the handler has written nothing yet
// (an event stream's first flush).
func (w *firstWrite) Flush() {
	w.ResponseRecorder.Flush()
	w.once.Do(func() { close(w.got) })
}

// goroutineDumpLines is how much of a goroutine dump goes into an error text.
const goroutineDumpLines = 200

var dumpNameUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// goroutineDump captures every goroutine's stack for a probe that hung, writes
// the full dump to a file under the test's temp dir named after the method,
// path and principal, and returns text for the error: the file's path and the
// first goroutineDumpLines lines of the dump, so a CI log names the blocking
// call. The file goes with the temp dir when the test ends, so the excerpt is
// what outlives the run. It is called only on the two hang paths of probeOnce.
func (h *Registered) goroutineDump(method, path, principal string) string {
	buf := new(bytes.Buffer)
	_ = pprof.Lookup("goroutine").WriteTo(buf, 2)
	dump := buf.String()
	name := dumpNameUnsafe.ReplaceAllString(method+"-"+path+"-"+principal, "_") + ".goroutines.txt"
	file := filepath.Join(h.t.TempDir(), name)
	where := "full dump: " + file
	if err := os.WriteFile(file, buf.Bytes(), 0o600); err != nil {
		where = fmt.Sprintf("full dump not written (%v)", err)
	}
	lines := strings.SplitN(dump, "\n", goroutineDumpLines+1)
	if len(lines) > goroutineDumpLines {
		lines = lines[:goroutineDumpLines]
	}
	return fmt.Sprintf("%s\nfirst %d lines of the goroutine dump:\n%s", where, goroutineDumpLines, strings.Join(lines, "\n"))
}

// probeWaits is how long probeOnce waits at each step.
type probeWaits struct {
	// noStatus is how long a handler may take to write its first status.
	noStatus time.Duration
	// afterStatus is how long a handler that has written its status runs on
	// before the request is cancelled: long enough for one that finishes at once.
	afterStatus time.Duration
	// afterCancel is how long a handler gets to return once its request is
	// cancelled and its writes fail with errClientGone. A handler that honours the
	// context or stops on a write error returns in milliseconds; this only bounds
	// one that does neither, so it is a hang detector and not a budget for work
	// the handler still has to do.
	afterCancel time.Duration
}

var defaultProbeWaits = probeWaits{noStatus: 30 * time.Second, afterStatus: 250 * time.Millisecond, afterCancel: 20 * time.Second}

// serveProbe runs req through handler in its own goroutine and answers with the
// recorder once the handler has returned. The handler runs on a firstWrite, so
// the status is read at its first write; if the handler is still running after
// waits.afterStatus the request is cancelled (cancel must cancel req's context),
// which fails its later writes, and the handler then has waits.afterCancel to
// return. A handler that writes no status in waits.noStatus, or does not return
// after the cancel, is an error carrying dump(), taken while the handler is
// still where it blocked.
func serveProbe(handler http.Handler, req *http.Request, cancel context.CancelFunc, waits probeWaits, dump func() string) (*httptest.ResponseRecorder, error) {
	w := &firstWrite{ResponseRecorder: httptest.NewRecorder(), ctx: req.Context(), got: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(w, req)
	}()
	select {
	case <-done:
	case <-w.got:
		select {
		case <-done:
		case <-time.After(waits.afterStatus):
			cancel()
			select {
			case <-done:
			case <-time.After(waits.afterCancel):
				return nil, fmt.Errorf("the handler did not return after its request was cancelled\n%s", dump())
			}
		}
	case <-time.After(waits.noStatus):
		// The dump comes before the cancel, so the handler is still where it blocked.
		d := dump()
		cancel()
		return nil, fmt.Errorf("no status within %s\n%s", waits.noStatus, d)
	}
	return w.ResponseRecorder, nil
}

// probeOnce sends one request as p through the root handler and answers with its
// status line. The handler runs in its own goroutine: once it has written a status
// the request is cancelled if the handler is still running, and the call returns
// when the handler has.
func (h *Registered) probeOnce(p *Principal, method, path string, body any, ri *httpapi.RouteInfo) (Result, error) {
	h.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return Result{}, err
		}
		rd = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var req *http.Request
	if rd != nil {
		req = httptest.NewRequest(method, path, rd).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil).WithContext(ctx)
	}
	req.RemoteAddr = h.peerFor(p)
	switch {
	case p.cookie != nil:
		req.AddCookie(p.cookie)
	case p.bearer != "":
		req.Header.Set("Authorization", "Bearer "+p.bearer)
	case p.access != "":
		req.Header.Set("Cf-Access-Jwt-Assertion", p.access)
	}
	rec, err := serveProbe(h.Handler, req, cancel, defaultProbeWaits, func() string {
		return h.goroutineDump(method, path, p.Name)
	})
	if err != nil {
		return Result{}, fmt.Errorf("%s %s as %s: %w", method, path, p.Name, err)
	}
	res := resultOf(rec, ri)
	h.notRateLimited(res, method, path, p.Name)
	return res, nil
}

// coreLogoutRoute is core's logout, which ends the caller's own session.
const coreLogoutRoute = "/api/core/v1/auth/logout"

// coreLogoutRefuses are the session principals core's logout refuses: the
// fp-worker session holds only the worker grants, not core:self. Every other
// session principal must be signed out by it.
var coreLogoutRefuses = []string{"session:fp-worker"}

// coreLogout is the session killer after HEAD's logout route was probed as p, a
// session principal. HEAD's route answers 410 under core identity and changes no
// state, so p's session must still answer its canary as before; core's logout
// then ends it, and the canary must answer 401. A principal of coreLogoutRefuses
// must be refused (401 or 403) and is left as it is; any other principal core's
// logout refuses is a failure, so a core logout that refused everyone fails here.
// Either way it fails is recorded in pass.logoutLeftSession. The caller signs p
// in again.
func (h *Registered) coreLogout(p *Principal, canaryBefore int, pass *oraclePass) {
	h.t.Helper()
	if got := h.canaryFor(p); got != canaryBefore {
		pass.logoutLeftSession = append(pass.logoutLeftSession,
			fmt.Sprintf("%s: HEAD's logout route changed the session: canary %d before, %d after", p.Name, canaryBefore, got))
	}
	res, err := h.probeOnce(p, http.MethodPost, coreLogoutRoute, nil, nil)
	if slices.Contains(coreLogoutRefuses, p.Name) {
		if err != nil || (res.Status != http.StatusUnauthorized && res.Status != http.StatusForbidden) {
			pass.logoutLeftSession = append(pass.logoutLeftSession,
				fmt.Sprintf("%s: core's logout answered %d (%v), want the refusal of a principal without core:self", p.Name, res.Status, err))
		}
		return
	}
	if err != nil || res.Status >= 300 {
		pass.logoutLeftSession = append(pass.logoutLeftSession, fmt.Sprintf("%s: core's logout answered %d (%v)", p.Name, res.Status, err))
		return
	}
	if got := h.canaryFor(p); got != http.StatusUnauthorized {
		pass.logoutLeftSession = append(pass.logoutLeftSession,
			fmt.Sprintf("%s: core's logout left the session live: canary answers %d", p.Name, got))
	}
}

// ---- one principal's pass ----

// oracleCell is one answered probe.
type oracleCell struct {
	letter byte
	status int
	// res is the whole answer of a refusal (a D cell), so a hand-written table row
	// is checked with h.Refused on it; an admit keeps none.
	res Result
}

// cellOf is the cell a probe answered with letter.
func cellOf(letter byte, res Result) oracleCell {
	c := oracleCell{letter: letter, status: res.Status}
	if letter == 'D' {
		c.res = res
	}
	return c
}

// probeCell sends the recorder's request for route r as p.
func (h *Registered) probeCell(p *Principal, r r0Route, ri *httpapi.RouteInfo) (Result, error) {
	h.t.Helper()
	path, body := probeRequest(r.Method, r, p.Name)
	return h.probeOnce(p, r.Method, path, body, ri)
}

func (h *Registered) canaryFor(p *Principal) int {
	h.t.Helper()
	res, err := h.probeOnce(p, http.MethodGet, canaryRoute(p), nil, nil)
	if err != nil {
		h.t.Fatalf("canary of %s: %v", p.Name, err)
	}
	return res.Status
}

// oraclePass is everything one boot's principals answered for R0's routes.
type oraclePass struct {
	// cells[route key][principal name]
	cells map[string]map[string]oracleCell
	// probed are R0's routes a registered pattern judges by stage 13.
	probed []string
	// delegated are R0's routes the flip registers as OwnAuth: stage 13 never runs on
	// them and ABS's own check answers (B10e3's replay holds them).
	delegated []string
	// unregistered are R0's routes no registered pattern matches.
	unregistered []string
	// unregisteredAnswers[route key][principal name] is the status the flip answers.
	unregisteredAnswers map[string]map[string]int
	// notJudged are routes stage 13 must judge where an anonymous request was not
	// refused by stage 13: an admit there would be the handler's, a hole.
	notJudged []string
	// noVerdict are probes that answered a 429 or failed to answer.
	noVerdict []string
	// serverErrors counts the 5xx answers per route (a handler's, behind an admit).
	serverErrors map[string]int
	// recorded is the verdicts.json name each principal's cells are held to: its own,
	// or its imported twin's for a core-native key.
	recorded map[string]string
	// canary is each principal's canary status before its pass.
	canary map[string]int
	// canaryDrift lists principals whose canary changed over their pass.
	canaryDrift []string
	// noKind[def ID][principal name] is the status of a recorded task start whose
	// def core has no kind for (tasks.unknown_kind): nothing can start, so the cell
	// carries no reach information and registeredTasksWithoutKind pins the set.
	noKind map[string]map[string]int
	// logoutLeftSession lists session principals whose session HEAD's logout
	// route ended (it answers 410 under core identity and must change nothing),
	// or whose session core's logout, sent right after it, did not end.
	logoutLeftSession []string
}

// frontedBy is whether stage 13 stands in front of ri: an anonymous request to it is
// refused with stage 13's authentication_required (read through probeOnce, so an
// unfronted event stream cannot block the sweep).
func (h *Registered) frontedBy(cache map[string]bool, ri *httpapi.RouteInfo) bool {
	key := ri.Method + " " + ri.Pattern
	if v, ok := cache[key]; ok {
		return v
	}
	res, err := h.probeOnce(&Principal{Name: Anonymous}, ri.Method, probePath(ri.Pattern), nil, ri)
	ok := err == nil && res.Stage13 == Stage13Refused && res.Code == "authentication_required"
	cache[key] = ok
	return ok
}

// runOracle probes every R0 route as every principal of this boot.
func (h *Registered) runOracle(r0 r0Recording) *oraclePass {
	h.t.Helper()
	pass := &oraclePass{
		cells:               map[string]map[string]oracleCell{},
		unregisteredAnswers: map[string]map[string]int{},
		serverErrors:        map[string]int{},
		canary:              map[string]int{},
		recorded:            map[string]string{},
	}
	front := map[string]bool{}

	type target struct {
		r  r0Route
		ri *httpapi.RouteInfo
	}
	var targets, strays []target
	for _, r := range r0.Routes {
		ri := h.match(r.Method, probePath(r.Path))
		switch {
		case ri == nil:
			pass.unregistered = append(pass.unregistered, r.key())
			strays = append(strays, target{r: r})
		case ri.OwnAuth:
			pass.delegated = append(pass.delegated, r.key())
		default:
			targets = append(targets, target{r, ri})
			pass.probed = append(pass.probed, r.key())
		}
	}
	// The session killer goes last, as the recorder orders it.
	sort.SliceStable(targets, func(i, j int) bool {
		return targets[i].r.key() != "POST "+logoutPath && targets[j].r.key() == "POST "+logoutPath
	})
	if !h.cfg.AuthOff {
		for _, tg := range targets {
			if judged(tg.ri) && !h.frontedBy(front, tg.ri) {
				pass.notJudged = append(pass.notJudged, tg.r.key())
			}
		}
	}

	for _, p := range h.Principals {
		if p.Name == Owner {
			continue // the owner boot's own cells are B10e1r's; the owner has no R0 recording
		}
		pass.recorded[p.Name] = p.Recorded()
		before := h.canaryFor(p)
		pass.canary[p.Name] = before
		for _, tg := range targets {
			res, err := h.probeCell(p, tg.r, tg.ri)
			key := tg.r.key()
			if pass.cells[key] == nil {
				pass.cells[key] = map[string]oracleCell{}
			}
			switch {
			case err != nil:
				pass.noVerdict = append(pass.noVerdict, fmt.Sprintf("%s as %s: %v", key, p.Name, err))
				continue
			case res.Status == http.StatusTooManyRequests:
				pass.noVerdict = append(pass.noVerdict, fmt.Sprintf("%s as %s: 429 (the limiter answered, not stage 13)", key, p.Name))
				continue
			}
			if res.Status >= 500 {
				pass.serverErrors[key]++
			}
			pass.cells[key][p.Name] = cellOf(res.Verdict(), res)
			if key == "POST "+logoutPath && p.cookie != nil {
				h.coreLogout(p, before, pass)
				p.peer = h.nextPeer()
				p.cookie = h.login(p, passwordFor(p.User))
			}
		}
		for _, st := range strays {
			path, body := probeRequest(st.r.Method, st.r, p.Name)
			res, err := h.probeOnce(p, st.r.Method, path, body, nil)
			if err != nil {
				pass.noVerdict = append(pass.noVerdict, fmt.Sprintf("%s as %s: %v", st.r.key(), p.Name, err))
				continue
			}
			if pass.unregisteredAnswers[st.r.key()] == nil {
				pass.unregisteredAnswers[st.r.key()] = map[string]int{}
			}
			pass.unregisteredAnswers[st.r.key()][p.Name] = res.Status
		}
		if after := h.canaryFor(p); after != before {
			pass.canaryDrift = append(pass.canaryDrift, fmt.Sprintf("%s: canary %d before its pass, %d after", p.Name, before, after))
		}
	}
	return pass
}

// ---- task starts and approvals ----

// Under the tasks flip HEAD's v3 start and approve routes are deleted
// (routesDeletedAtTheTasksFlip) and core's task routes replace them: a start is
// POST /api/core/v1/tasks/definitions/{kind}/runs, the kind kindrename's for the
// recorded def ID, and an approval is POST /api/core/v1/tasks/runs/{id}/approve.
const (
	taskStartRoute   = "/api/core/v1/tasks/definitions/:kind/runs"
	taskApproveRoute = "/api/core/v1/tasks/runs/:id/approve"
	taskStartKey     = "TASK-START "
	taskApproveKey   = "TASK-APPROVE "
	// taskProbeRow names no row of any plan: an approval that gets past every
	// check fails on it (ErrRowNotInPlan) and approves nothing.
	taskProbeRow = "r2reach-no-such-row"
)

// taskProbeBody is the start every recorded task is sent. PrioritySystem is
// refused on a module kind after the start permission (permitPriority), and the
// params, a JSON string, decode into no kind's params (5T.5: validated at start,
// also after the permission): a core kind, which may take PrioritySystem, fails
// there. An admitted start therefore begins no run.
var taskProbeBody = map[string]any{"priority": "system", "params": "r2reach-not-params"}

// taskButtonRoutes are HEAD's scan.trigger button routes that start a task
// without the task API's settings.manage (owner decision 2026-12-06: the native
// kind keeps the button's access, scanButtonStart in internal/plugins/dedup and
// acoustid, reconcile_ops.go). Under the tasks flip one start rule serves both
// ways in, so HEAD's reach to start the kind is the union of the two: the task
// start's recorded letter, or the button route's.
var taskButtonRoutes = map[string]string{
	"dedup.full-scan":             "POST /api/v1/dedup/scan",
	"dedup.llm-review":            "POST /api/v1/dedup/scan-llm",
	"dedup.purge-stale":           "POST /api/v1/dedup/purge-stale",
	"dedup.embed-scan":            "POST /api/v1/dedup/embed",
	"dedup.split-book-scan":       "POST /api/v1/dedup/split-book-scan",
	"acoustid.scan":               "POST /api/v1/dedup/scan-acoustid",
	"acoustid.reset-all":          "POST /api/v1/dedup/reset-acoustid",
	"acoustid.fingerprint-rescan": "POST /api/v1/dedup/fingerprint-rescan",
	"reconcile.scan":              "POST /api/v1/operations/reconcile/scan",
}

// taskSettingsRoute is HEAD's settings-only start, POST /api/v1/tasks/:name/run
// (settings.manage). The tasks flip deletes it, and a kind HEAD started that way
// keeps a Start that names the settings.manage expansion in full, with no start
// floor (design task-start-app-corequirement-design.md v1.5.1, ruling D3: the
// books table's reasonSettingsRoute rows). Its HEAD reach to start the kind is
// therefore the union of the recorded task start and this route.
const taskSettingsRoute = "POST /api/v1/tasks/:name/run"

// taskSettingsRouteDefs are the recorded defs whose native kind is one of the
// settings-route kinds (internal/books task_start_corequirements.go,
// reasonSettingsRoute, plus the two HEAD maintenance defs kindrename sends to
// core kinds that HEAD started on the same route: purge-old-logs and
// db-optimize, reasonCoreNotInClass). The cutover package cannot import books,
// so the list is pinned here, and the oracle fails on a listed def R0 did not
// record a start of.
var taskSettingsRouteDefs = []string{
	"acoustid.backfill",
	"acoustid.lookup-online",
	"catalog.harvest-authors",
	"dedup.label-refinement",
	"identification.advance",
	"library.size-refresh",
	"maintenance.ai-dedup-batch",
	"maintenance.author-split-scan",
	"maintenance.cleanup-activity-log",
	"maintenance.cleanup-old-backups",
	"maintenance.db-optimize",
	"maintenance.file-integrity-check",
	"maintenance.metadata-refresh",
	"maintenance.nightly-compact-activity-log",
	"maintenance.orphan-book-files-cleanup",
	"maintenance.prune-ai-journal",
	"maintenance.purge-deleted",
	"maintenance.purge-old-logs",
	"maintenance.reports-prune",
	"maintenance.resolve-production-authors",
	"maintenance.temp-file-cleanup",
	"maintenance.tombstone-cleanup",
	"maintenance.transcode-temp-cleanup",
	"maintenance.trash-cleanup",
	"metafetch.asin-backfill",
	"scheduler.metadata-upgrade",
}

// taskStartUnion is a recorded task start's letters and statuses with its
// button route's admits folded in (taskButtonRoutes), or HEAD's settings route's
// (taskSettingsRouteDefs): a principal the route admitted is an A with no
// recorded status.
func taskStartUnion(r0 r0Recording, t r0Task) (string, []int) {
	route, ok := taskButtonRoutes[t.ID]
	if !ok && slices.Contains(taskSettingsRouteDefs, t.ID) {
		route, ok = taskSettingsRoute, true
	}
	if !ok {
		return t.Verdict, t.Status
	}
	for _, rt := range r0.Routes {
		if rt.key() != route {
			continue
		}
		v, st := []byte(t.Verdict), slices.Clone(t.Status)
		for i := range v {
			if i < len(rt.Verdict) && rt.Verdict[i] == 'A' && v[i] == 'D' {
				// The button answered its own request, not the probe's: only
				// the letter carries over (status 0: no class to compare).
				v[i], st[i] = 'A', 0
			}
		}
		return string(v), st
	}
	return t.Verdict, t.Status
}

// taskRoutes are R0's recorded task starts and approvals as pseudo-routes of the
// recording, in the key form the comparison uses: one letter per recorded
// principal (the auth-disabled one is never asked).
func taskRoutes(r0 r0Recording) []r0Route {
	var out []r0Route
	for _, t := range r0.Tasks {
		v, st := taskStartUnion(r0, t)
		out = append(out, r0Route{Method: "TASK-START", Path: t.ID, Verdict: v, Status: st})
	}
	for _, a := range r0.Approvals {
		def, _ := a.Run["def_id"].(string)
		out = append(out, r0Route{Method: "TASK-APPROVE", Path: def, Verdict: a.Verdict, Status: a.Status})
	}
	return out
}

// taskKind is the core kind a start of the recorded def ID goes to: kindrename's
// target, with a run-level rule applied to empty params (a repairs def, whose
// kind needs a fixer_id, has none and answers ok false).
func taskKind(defID string) (string, bool) {
	tgt, err := kindrename.Resolve(defID)
	if err != nil {
		return "", false
	}
	rt, err := tgt.ForRun(nil)
	if err != nil || rt.Kind == "" {
		return "", false
	}
	return string(rt.Kind), true
}

// runTasks sends the recorder's task starts and approvals as every principal of an
// auth-on boot and adds each answer to pass.cells under its pseudo-route key.
// A task start that an authorized principal gets past the checks must fail
// validation: a status that starts a run is a finding (pass.noVerdict), because
// the cell proves reach and the probe may have started work (taskProbeBody says
// why an admitted start fails). A start of a def core has no kind for answers
// 404 tasks.unknown_kind to everyone; it goes to pass.noKind, not to the cells.
func (h *Registered) runTasks(r0 r0Recording, pass *oraclePass) {
	h.t.Helper()
	start := h.match(http.MethodPost, probePath(taskStartRoute))
	approve := h.match(http.MethodPost, probePath(taskApproveRoute))
	if start == nil || approve == nil {
		h.t.Fatalf("the flip registers no pattern for %s (%v) or %s (%v)", taskStartRoute, start != nil, taskApproveRoute, approve != nil)
	}
	for _, p := range h.Principals {
		if p.Name == Owner || p.Name == Authoff {
			continue // the recorder never started a task as the auth-disabled principal
		}
		before := h.canaryFor(p)
		for _, t := range r0.Tasks {
			key := taskStartKey + t.ID
			kind, ok := taskKind(t.ID)
			if !ok {
				kind = "r2reach-no-kind" // fails the kind grammar: 404 tasks.unknown_kind
			}
			res, err := h.probeOnce(p, http.MethodPost, "/api/core/v1/tasks/definitions/"+kind+"/runs", taskProbeBody, start)
			if err == nil && res.Status == http.StatusNotFound && problemCode(res) == "tasks.unknown_kind" {
				if pass.noKind == nil {
					pass.noKind = map[string]map[string]int{}
				}
				if pass.noKind[t.ID] == nil {
					pass.noKind[t.ID] = map[string]int{}
				}
				pass.noKind[t.ID][p.Name] = res.Status
				continue
			}
			h.recordTaskCell(pass, key, p, res, err, map[int]bool{400: true, 409: true, 422: true})
		}
		for _, a := range r0.Approvals {
			def, _ := a.Run["def_id"].(string)
			res, err := h.probeOnce(p, http.MethodPost, "/api/core/v1/tasks/runs/"+a.RunID+"/approve", map[string]any{"rows": []string{taskProbeRow}}, approve)
			if p.Name == "session:admin" {
				h.t.Logf("approval probe of %s (%s) as session:admin: %d %s", a.RunID, def, res.Status, res.excerpt())
			}
			h.recordTaskCell(pass, taskApproveKey+def, p, res, err, map[int]bool{400: true, 409: true, 422: true})
		}
		if after := h.canaryFor(p); after != before {
			pass.canaryDrift = append(pass.canaryDrift, fmt.Sprintf("%s: canary %d before its task pass, %d after", p.Name, before, after))
		}
	}
}

// recordTaskCell adds one task cell. A refusal is D; a status in reached is A; any
// other status is not a verdict (an approval that never reached the approver
// check is R0's N) and a task start that was not refused and did not fail
// validation is listed as a finding.
func (h *Registered) recordTaskCell(pass *oraclePass, key string, p *Principal, res Result, err error, reached map[int]bool) {
	h.t.Helper()
	if err != nil {
		pass.noVerdict = append(pass.noVerdict, fmt.Sprintf("%s as %s: %v", key, p.Name, err))
		return
	}
	if pass.cells[key] == nil {
		pass.cells[key] = map[string]oracleCell{}
	}
	switch {
	case res.Status == http.StatusUnauthorized || res.Status == http.StatusForbidden:
		pass.cells[key][p.Name] = cellOf('D', res)
	case res.Status == http.StatusNotFound && problemCode(res) == "tasks.run_not_found":
		// core answers a run the caller may not view as not found (05-tasks); the
		// approval's run exists (the admin session's probe reaches the approver).
		pass.cells[key][p.Name] = cellOf('D', res)
	case reached[res.Status]:
		pass.cells[key][p.Name] = cellOf('A', res)
	case strings.HasPrefix(key, taskApproveKey):
		pass.cells[key][p.Name] = cellOf('N', res)
	default:
		pass.noVerdict = append(pass.noVerdict, fmt.Sprintf("%s as %s: %d (neither a refusal nor a validation failure: the probe may have started a run)", key, p.Name, res.Status))
	}
}

// ---- comparing with R0 ----

// oracleDiff is one cell where the flip and R0 disagree: in the letter, or in the class
// of the status (StatusClass) with the letter the same. r0Status is the status R0
// recorded, 0 where the recording holds none; r0Class is its class.
type oracleDiff struct {
	route, principal string
	r0, flip         byte
	r0Status         int
	r0Class          string
	status           int
	res              Result // the flip's refusal (a D cell)
}

func (d oracleDiff) cell() string { return d.route + " / " + d.principal }

func (d oracleDiff) String() string {
	if d.r0 == d.flip {
		return fmt.Sprintf("%s: letter %c both, but R0 answered %d (%s) and the flip %d (%s)", d.cell(), d.r0, d.r0Status, d.r0Class, d.status, StatusClass(d.status))
	}
	return fmt.Sprintf("%s: R0 %c (%d, %s), flip %c (%d, %s)", d.cell(), d.r0, d.r0Status, d.r0Class, d.flip, d.status, StatusClass(d.status))
}

// compareToR0 lists every differing cell and how many cells it compared. A cell
// differs when the letters differ, and also when they agree but the class of the
// status does not (StatusClass): a route that answered 200 at R0 and 410 on the flip
// is the letter A twice, and only the class shows it. A cell whose R0 status the
// recording lacks is compared by letter alone.
func compareToR0(r0 r0Recording, pass *oraclePass) (diffs []oracleDiff, compared int) {
	idx := map[string]int{}
	for i, n := range r0.Principals {
		idx[n] = i
	}
	for _, r := range append(slices.Clone(r0.Routes), taskRoutes(r0)...) {
		for n, c := range pass.cells[r.key()] {
			rec := pass.recorded[n]
			if idx[rec] >= len(r.Verdict) {
				continue // the recorder never asked this principal (the auth-disabled one)
			}
			if r.Verdict[idx[rec]] == 'N' || c.letter == 'N' {
				continue // no reach information
			}
			compared++
			want := r.Verdict[idx[rec]]
			var r0St int
			if idx[rec] < len(r.Status) {
				r0St = r.Status[idx[rec]]
			}
			if want != c.letter || (r0St > 0 && StatusClass(r0St) != StatusClass(c.status)) {
				diffs = append(diffs, oracleDiff{route: r.key(), principal: n, r0: want, flip: c.letter, r0Status: r0St, r0Class: StatusClass(r0St), status: c.status, res: c.res})
			}
		}
	}
	sort.Slice(diffs, func(i, j int) bool { return diffs[i].cell() < diffs[j].cell() })
	return diffs, compared
}

// ---- the known differences, as named tables ----

// diffRow is one family of expected differences: every route in routes, for every
// principal in who, answers HEAD letter r0 at R0 and letter flip with status on the
// flip.
type diffRow struct {
	routes []string
	who    []string
	r0     byte
	flip   byte
	status int
	why    string
	// handler: the flip's refusal is the handler's, behind an admit by stage 13; a
	// cell of the row that stage 13 refused fails.
	handler bool
	// code, when set, is the flip's problem code, exactly (stage 13's); a row that
	// leaves it empty does not assert one.
	code string
	// r0Class, when set, is the StatusClass of R0's recorded status for every cell of
	// the row. A row whose letters agree (r0 == flip) lists a change of class alone and
	// must set it: it is what the row accepts, and the cell fails if R0's class is
	// anything else.
	r0Class string
}

// diffTable is a named set of rows with the exact number of cells it claims. A
// principal with a core-native twin (Principal.Twin) differs exactly as its
// imported twin does, and those cells are counted apart: want is the cells of the
// recorded principals, wantTwin the cells of their core-key twins.
type diffTable struct {
	name     string
	want     int
	wantTwin int
	rows     []diffRow
}

func (tb diffTable) expand() map[string]diffRow {
	out := map[string]diffRow{}
	for _, row := range tb.rows {
		for _, r := range row.routes {
			for _, w := range row.who {
				out[r+" / "+w] = row
			}
		}
	}
	return out
}

// twins are the cells of the core-native keys that mirror the cells of cells: the same
// route for the principal whose Twin is the recorded one, with the same row.
func (h *Registered) twins(cells map[string]diffRow) map[string]diffRow {
	byRecorded := map[string]string{}
	for _, p := range h.Principals {
		if p.Core {
			byRecorded[p.Twin] = p.Name
		}
	}
	out := map[string]diffRow{}
	for k, row := range cells {
		i := strings.LastIndex(k, " / ")
		if tw, ok := byRecorded[k[i+3:]]; ok {
			out[k[:i]+" / "+tw] = row
		}
	}
	return out
}

// handlerCells are the cells HEAD's handler, not its router, refuses: the 11 cells
// the removed evaluator's handler-admin pin hid (reachPinnedCells) and the eight
// auth-off cells of reachHandlerRefusalCells, split by the boot that has the
// principal. Each is a route stage 13 may admit and the handler refuses, so the
// oracle's comparison already holds the flip's letter to R0's D: this lists them so
// a vanished cell, or one the flip answers with anything but a 401 or 403, fails by
// name, and counts the ones stage 13 itself refuses.
func handlerCells(authOff bool) []string {
	var out []string
	for _, c := range cutover.ReachPinnedCells() {
		i := strings.LastIndex(c, " / ")
		j := strings.Index(c[i:], ": R0")
		who := c[i+3 : i+j]
		if (who == Authoff) == authOff {
			out = append(out, c[:i]+" / "+who)
		}
	}
	if authOff {
		for _, route := range cutover.ReachHandlerRefusalCells() {
			// A route the flip deleted is not swept (registeredDeletedAtFlip):
			// TestReachRegisteredPath_HandlerRefusals holds the cell on its
			// successor (POST /api/v3/ops/runs/:id/approve: core's approve).
			if method, path, _ := strings.Cut(route, " "); deletedAtFlip(method, path) {
				continue
			}
			out = append(out, route+" / "+Authoff)
		}
	}
	return out
}

// checkHandlerCells holds handlerCells (and their core-key twins) to R0's D.
func (h *Registered) checkHandlerCells(t *testing.T, pass *oraclePass, authOff bool) (cells, byStage13 int) {
	t.Helper()
	listed := map[string]diffRow{}
	for _, k := range handlerCells(authOff) {
		listed[k] = diffRow{}
	}
	maps.Copy(listed, h.twins(listed))
	for k := range listed {
		i := strings.LastIndex(k, " / ")
		route, who := k[:i], k[i+3:]
		c, ok := pass.cells[route][who]
		switch {
		case !ok:
			t.Errorf("handler cell %s was not sent", k)
		case c.letter != 'D':
			t.Errorf("WIDENING: the flip admits where HEAD's handler refused: %s answered %d", k, c.status)
		default:
			cells++
			if c.res.Stage13 == Stage13Refused {
				byStage13++
			}
		}
	}
	return cells, byStage13
}

// checkR2OnlyLetters holds the routes R0 never recorded to the letters
// reachWantR2OnlyVerdicts pins, for the principals this boot has. The letter is
// stage 13's own: admitted or not, whatever the handler then answers.
func (h *Registered) checkR2OnlyLetters(t *testing.T, r0 r0Recording, authOff bool) {
	t.Helper()
	for route, want := range cutover.ReachWantR2OnlyVerdicts() {
		if len(want) != len(r0.Principals) {
			t.Errorf("%s: %d letters pinned for %d recorded principals", route, len(want), len(r0.Principals))
			continue
		}
		method, path, _ := strings.Cut(route, " ")
		ri := h.match(method, probePath(path))
		if ri == nil {
			t.Errorf("%s is pinned as an R2-only route and the flip registers no pattern for it", route)
			continue
		}
		for i, name := range r0.Principals {
			if (name == Authoff) != authOff {
				continue
			}
			res, err := h.probeCell(h.Principal(name), r0Route{Method: method, Path: path}, ri)
			if err != nil {
				t.Errorf("%s as %s: %v", route, name, err)
				continue
			}
			got := byte('D')
			if res.Admitted() {
				got = 'A'
			}
			if got != want[i] {
				t.Errorf("R2-only route %s as %s: stage 13 gives %c, pinned %c (%d)", route, name, got, want[i], res.Status)
			}
		}
	}
}

// checkDiffs holds every differing cell to the tables: a cell no table lists is an
// unlisted narrowing (or a WIDENING when R0 refused it), a listed cell that no
// longer differs fails, and so does a table whose expansion is not the count it
// claims.
func (h *Registered) checkDiffs(t *testing.T, diffs []oracleDiff, tables []diffTable) {
	t.Helper()
	for _, problem := range h.diffProblems(diffs, tables, h.Refused) {
		t.Error(problem)
	}
}

// diffProblems is checkDiffs's judgement as data: one line per problem. refused is
// h.Refused for a real boot; a synthetic set (the class cells of
// reach_status_class_test.go) passes a stub, since it has no answer to read.
func (h *Registered) diffProblems(diffs []oracleDiff, tables []diffTable, refused func(Result, int, string) bool) []string {
	var out []string
	problemf := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	expect := map[string]diffRow{}
	for _, tb := range tables {
		cells := tb.expand()
		twin := h.twins(cells)
		if len(cells) != tb.want || len(twin) != tb.wantTwin {
			problemf("table %q expands to %d cells and %d core-key twin cells, claims %d and %d", tb.name, len(cells), len(twin), tb.want, tb.wantTwin)
		}
		for _, row := range tb.rows {
			// A widening cannot be listed. The one R0-D, flip-A row a table may
			// hold is a retired stub's 410 Gone, which reaches nothing.
			if row.r0 == 'D' && row.flip == 'A' && row.status != http.StatusGone {
				problemf("table %q lists a widening (R0 D, flip A with %d) for %v: only a retired stub's 410 may be listed", tb.name, row.status, row.routes)
			}
			// A row whose letters agree accepts a change of class and nothing else:
			// it names the class R0 answered, and the class the flip answers differs.
			if row.r0 == row.flip && (row.r0Class == "" || row.r0Class == StatusClass(row.status)) {
				problemf("table %q lists a same-letter row for %v that names no change of class (R0 class %q, flip status %d)", tb.name, row.routes, row.r0Class, row.status)
			}
		}
		for _, m := range []map[string]diffRow{cells, twin} {
			for k, row := range m {
				if _, dup := expect[k]; dup {
					problemf("cell %s is in two tables", k)
				}
				expect[k] = row
			}
		}
	}
	seen := map[string]bool{}
	for _, d := range diffs {
		row, ok := expect[d.cell()]
		switch {
		case !ok && d.r0 == 'D':
			problemf("WIDENING: the flip admits where HEAD refused: %s", d)
		case !ok && d.r0 == d.flip:
			problemf("unlisted change of status class: %s", d)
		case !ok:
			problemf("unlisted narrowing: %s", d)
		case row.r0 != d.r0 || row.flip != d.flip:
			problemf("%s: the table says R0 %c, flip %c (%d)", d, row.r0, row.flip, row.status)
		case row.r0Class != "" && row.r0Class != d.r0Class:
			problemf("%s: the table says R0 answered class %s", d, row.r0Class)
		case row.flip == 'A' && row.status != d.status:
			problemf("%s: the table says the flip admits with %d", d, row.status)
		case row.flip == 'D' && !refused(d.res, row.status, row.code):
			// Refused reported the status or code that differs.
		case row.handler && d.res.Stage13 == Stage13Refused:
			problemf("%s: the table says the handler refuses behind an admit, stage 13 refused", d)
		default:
			seen[d.cell()] = true
		}
	}
	for k := range expect {
		if !seen[k] {
			problemf("listed difference no longer differs: %s", k)
		}
	}
	return out
}

var (
	fpWorkerKeys = []string{"key:fp-worker:view", "key:fp-worker:settings", "key:fp-worker:users"}
	adminKeys    = []string{"key:admin:every", "key:admin:empty"}
)

// registeredFPWorkerNarrowing: a key whose owner holds only the fp-worker role
// reaches no authenticated-only route. 31 routes x 3 keys. It is the F4-07 golden's
// 96-cell row (05-rbac 6.3), now measured through stage 13. Ruled 2026-11-22: the
// fingerprint worker never calls these routes; the PR body names the difference.
var registeredFPWorkerNarrowing = diffTable{
	name: "fp-worker keys reach no authenticated-only route",
	want: 93, // the fp-worker keys have no core-native twin (h.NoCoreTwin)
	rows: []diffRow{
		{
			routes: []string{
				"GET /api/v1/auth/me", "GET /api/v1/auth/sessions", "DELETE /api/v1/auth/sessions/:id",
				"GET /api/v1/auth/api-keys", "GET /api/v1/auth/api-keys/:id", "POST /api/v1/auth/api-keys",
				"DELETE /api/v1/auth/api-keys/:id", "POST /api/v1/auth/logout",
			},
			who: fpWorkerKeys, r0: 'A', flip: 'D', status: 403, code: "permission_denied",
			why: "credential-metadata routes: core's native successors need a principal that holds an ambient scope, and the fp-worker role holds none; GET /auth/me is the ruled known difference",
		},
		{
			routes: []string{
				"GET /api/v1/audiobooks/:id/state", "GET /api/v1/audiobooks/:id/position", "POST /api/v1/audiobooks/:id/position",
				"DELETE /api/v1/audiobooks/:id/status", "PATCH /api/v1/audiobooks/:id/status", "POST /api/v1/audiobooks/:id/status/repair",
				"GET /api/v1/books/:id/state", "GET /api/v1/books/:id/position", "POST /api/v1/books/:id/position",
				"DELETE /api/v1/books/:id/status", "PATCH /api/v1/books/:id/status", "POST /api/v1/books/:id/status/repair",
				"GET /api/v1/me/:status",
			},
			who: fpWorkerKeys, r0: 'A', flip: 'D', status: 403, code: "permission_denied",
			why: "per-user reading-state routes: Authenticated-only at HEAD, so a worker's key passed; the key's checker is empty after the cutover",
		},
		{
			routes: []string{
				"POST /api/v1/playlists", "GET /api/v1/playlists/:id", "PUT /api/v1/playlists/:id", "DELETE /api/v1/playlists/:id",
				"POST /api/v1/playlists/:id/books", "DELETE /api/v1/playlists/:id/books/:bookID",
				"POST /api/v1/playlists/:id/reorder", "POST /api/v1/playlists/:id/materialize", "GET /api/v1/playlists/:id/export.m3u",
			},
			who: fpWorkerKeys, r0: 'A', flip: 'D', status: 403, code: "permission_denied",
			why: "playlist routes: Authenticated-only at HEAD",
		},
		{
			routes: []string{"GET /metrics"},
			who:    fpWorkerKeys, r0: 'A', flip: 'D', status: 403, code: "permission_denied",
			why: "the metrics scrape: Authenticated-only at HEAD",
		},
	},
}

// registeredMetricsScope: the metrics flip (F8-04a) moved /metrics from gin,
// where any credential passed, to the kernel's Router.Infra mount, which needs
// core:metrics.read (05-metrics §6, SEC2-14; brief blocker 10). The imported keys
// keep their scrape: the cutover gives every imported key the ambient scopes
// (core:self, core:metrics.read, books:reading). A core-minted key holds only the
// scopes it was minted with, so the twelve whose scopes do not name
// core:metrics.read (and whose owner's role is not core:admin) are refused. They
// are listed by name, not as twins: their imported twins still answer 200.
var registeredMetricsScope = diffTable{
	name: "core-minted keys without core:metrics.read cannot scrape the kernel's /metrics (F8-04a)",
	want: 12,
	rows: []diffRow{{
		routes: []string{"GET /metrics"},
		who: []string{
			"corekey:admin:settings", "corekey:admin:users", "corekey:admin:view",
			"corekey:custom-all:empty", "corekey:custom-all:every", "corekey:custom-subset:empty",
			"corekey:editor:empty", "corekey:editor:every", "corekey:editor:view",
			"corekey:viewer:empty", "corekey:viewer:every", "corekey:viewer:view",
		},
		r0: 'A', flip: 'D', status: 403, code: "permission_denied",
		why: "05-metrics §6: the kernel's /metrics requires core:metrics.read; a core-minted key's scopes are exactly what it was minted with",
	}},
}

// registeredRuledNarrowings: the 6 cells F4-07 pinned (reachHandlerAdmin's
// narrowing rows), reproduced on the flip. F4-07's restore row is gone: B10y's
// ruling (ii) restores HEAD's owner gate, so a custom role holding settings.manage
// is admitted again while no owner is set.
var registeredRuledNarrowings = diffTable{
	name:     "narrowings ruled in F4-07 (05-rbac 6.2)",
	want:     6,
	wantTwin: 6,
	rows: []diffRow{
		{
			routes: []string{
				"PATCH /api/v1/admin/debug/books/:id", "PATCH /api/v1/admin/debug/book-files/:id", "POST /api/v1/admin/debug/edits/:edit_id/undo",
			},
			who: adminKeys, r0: 'A', flip: 'D', status: 403, code: "interactive_required",
			why: "05-rbac 6.2 / 4.4 rule 1: books:admin.debug is Sensitive, so a non-interactive principal is refused even with core:admin",
		},
	},
}

// The API restore while no owner is set (F4-08 S1) had a table here,
// registeredRestoreOperatorOnly, until the backup flip deleted POST
// /api/v1/backup/restore (registeredDeletedAtBackupFlip). Its successor, core's POST
// /api/core/v1/backups/{id}/restore, is not a recorded route; the same two cells
// (R0 A, flip 403 operator_only_until_owner_set) are held on it by
// TestReachRegisteredPath_HiddenHandlerChecks (rhrKnownNarrowing), and the boot
// tests in internal/books (identity_restore_operator_only_boot_test.go).

// registeredBootstrapRefused: the books bootstrap route under identity (B10bs). R0
// recorded 400 for every principal, the probe's empty body read first; the flip's
// handler refuses every caller with 401 invalid bootstrap token before it reads the
// body. Accepted by the coordinator's bootstrap ruling (2026-11-22 06:29, option 2):
// the token is redeemed at core's /api/core/v1/auth/bootstrap, and the cutover
// deletes HEAD's token rows. The auth-off boot's cell is its own table, because each
// boot's tables must name only cells that boot sends.
var (
	bootstrapRoute = []string{"POST /api/v1/auth/bootstrap"}
	bootstrapWhy   = "B10bs, coordinator ruling 11-22 06:29: the books route refuses before it reads a token; core's route redeems it"

	registeredBootstrapRefused = diffTable{
		name:     "the books bootstrap route refuses every caller under identity (B10bs)",
		want:     36,
		wantTwin: 18,
		rows: []diffRow{{
			routes: bootstrapRoute,
			who:    []string{"session:admin", "session:editor", "session:viewer", "session:fp-worker", "session:custom-all", "session:custom-subset", "session:custom-unknown", "key:admin:view", "key:admin:settings", "key:admin:users", "key:admin:worker", "key:admin:every", "key:admin:empty", "key:editor:view", "key:editor:settings", "key:editor:users", "key:editor:worker", "key:editor:every", "key:editor:empty", "key:viewer:view", "key:viewer:settings", "key:viewer:users", "key:viewer:worker", "key:viewer:every", "key:viewer:empty", "key:fp-worker:view", "key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:worker", "key:fp-worker:every", "key:fp-worker:empty", "key:custom-all:every", "key:custom-all:empty", "key:custom-subset:outside", "key:custom-subset:empty", "anonymous"},
			r0:     'A', flip: 'D', status: 401, code: "UNAUTHORIZED", handler: true,
			why: bootstrapWhy,
		}},
	}
	registeredBootstrapRefusedAuthOff = diffTable{
		name: "the books bootstrap route refuses the auth-disabled principal under identity (B10bs)",
		want: 1,
		rows: []diffRow{{
			routes: bootstrapRoute,
			who:    []string{Authoff}, r0: 'A', flip: 'D', status: 401, code: "UNAUTHORIZED", handler: true,
			why: bootstrapWhy,
		}},
	}
)

// registeredAuthOffTightening: the 9 cells of the auth-disabled principal that HEAD
// admitted and the flip refuses on purpose. Ruled by the coordinator (2026-11-22): these
// are RECORDED TIGHTENINGS, not defects. 05-rbac.md section 4.11, "Auth-off tightenings
// (SEC2-21, SEC5-8)" (a): every Guards.Interactive route refuses the auth-disabled
// principal, which is non-interactive, where HEAD's credential guard is a pass-through
// with auth off (internal/server/credential_routes.go:79-82); 05-authn.md section 4.11
// (SEC5-8, "a deliberate auth-off tightening"). R2's release note, 09-abo-on-core.md
// section 9.2.6 "Recorded changes (release notes)" and the row 26 of the changed-surfaces
// list, says: "With authentication off, credential, API-key, session, audit and backup
// routes now refuse requests; turn authentication on to use them." That sentence names
// credential, key, session, audit and backup routes only; the user-management, import-path,
// tool-install, update-apply and plugin-settings routes below are Interactive by the
// manifest and covered by (a)'s "every Guards.Interactive route", but not by the note's words.
//
// Two cells left the table at the flip (F4-08 r13): POST /api/v1/auth/temp-tokens is
// deleted (registeredDeletedAtFlip), so no boot judges it; and POST
// /api/v1/auth/api-keys/:id/rotate answers the auth-disabled principal 410 as HEAD
// did, now that the credential guard in front of the retired stub is gone. A third
// left at the backup flip (F8-04a): POST /api/v1/backup/restore is deleted
// (registeredDeletedAtBackupFlip); its successor, core's backup restore, is
// Interactive too and refuses the auth-disabled principal the same way
// (internal/books identity_restore_operator_only_boot_test.go). A fourth left at
// the F7-09 flip: PUT /api/v1/plugins/:id/settings is deleted with internal/plugin
// (registeredDeletedAtPluginsFlip); core's notify instance PUT replaces it.
var registeredAuthOffTightening = diffTable{
	name: "auth-off tightening: Guards.Interactive refuses the auth-disabled principal (05-rbac 4.11(a), 05-authn 4.11, SEC5-8)",
	want: 8,
	rows: []diffRow{
		{
			routes: []string{
				"POST /api/v1/import-paths", "POST /api/v1/tools/:name/install", "POST /api/v1/update/apply",
				"POST /api/v1/users/invite", "POST /api/v1/users/invites/:id/resend",
				"POST /api/v1/users/:id/deactivate", "POST /api/v1/users/:id/reactivate", "POST /api/v1/users/:id/reset-password",
			},
			who: []string{Authoff}, r0: 'A', flip: 'D', status: 403, code: "interactive_required",
			why: "05-rbac 4.11(a), 05-authn 4.11 (SEC5-8): Interactive by the manifest; the release note's wording does not name this route family",
		},
	},
}

// registeredRetiredRotate: POST /api/v1/auth/api-keys/:id/rotate, the stub HEAD
// retired (01-P81k), answers 410 Gone to every caller once the gin credential guard
// in front of it is gone (F4-08 B10g; approved reach contract, owner and coordinator
// rulings 2026-11-22). R0 recorded D for these keys: HEAD's guard refused an API key
// with 403 before the stub. The flip's letter A is the stub's 410, and nothing is
// minted. The sessions and the auth-disabled principal got the 410 at R0 too; the
// fp-worker principals, key:admin:worker and the anonymous caller are refused on the
// flip as at R0, so they are not differences.
// 21 recorded keys and their 14 core-native twins: the 35 cells of the contract.
var registeredRetiredRotate = diffTable{
	name:     "retired stub: 410 to every caller once the credential guard is gone",
	want:     21,
	wantTwin: 14,
	rows: []diffRow{{
		routes: []string{"POST /api/v1/auth/api-keys/:id/rotate"},
		who: []string{
			"key:admin:view", "key:admin:settings", "key:admin:users", "key:admin:every", "key:admin:empty",
			"key:editor:view", "key:editor:settings", "key:editor:users", "key:editor:worker", "key:editor:every", "key:editor:empty",
			"key:viewer:view", "key:viewer:settings", "key:viewer:users", "key:viewer:worker", "key:viewer:every", "key:viewer:empty",
			"key:custom-all:every", "key:custom-all:empty", "key:custom-subset:outside", "key:custom-subset:empty",
		},
		r0: 'D', flip: 'A', status: http.StatusGone,
		why: "retired stub: 410 to every caller once the credential guard is gone",
	}},
}

// registeredOwnerRouteOnly: under the tasks flip R0's task starts go to core's
// start route, which refuses a kind that declares OwnerRouteOnly to every caller
// who holds its Start (403 tasks.owner_route_only, after the permission check).
// The file-move kinds (internal/server t7GuardFileMoves) start only through
// their metadata routes, which judge the params (library.organize for a
// rename); core.diagnostics.export only through POST /api/core/v1/diagnostics;
// maintenance.user-merge only through the Users page's merge routes, which ask
// an interactive owner session and mint the grant a Live run redeems.
// HEAD's v3 start admitted the same callers (F5-18 step 5; 05-tasks OwnerRouteOnly).
var registeredOwnerRouteOnly = diffTable{
	name:     "owner-route-only kinds refuse the generic start (F5-18 step 5)",
	want:     6*6 + 4*3,
	wantTwin: 6*4 + 4*2,
	rows: []diffRow{
		{
			routes: []string{"TASK-START diagnostics.export", "TASK-START library.bulk-write-back", "TASK-START metadata.apply-when-scanned",
				"TASK-START metadata.batch-apply-cached", "TASK-START metadata.batch-save", "TASK-START maintenance.user-merge"},
			who: []string{"session:admin", "session:custom-all", "key:admin:every", "key:admin:empty", "key:custom-all:every", "key:custom-all:empty"},
			r0:  'A', flip: 'D', status: 403, code: "tasks.owner_route_only", handler: true,
			why: "the kind starts only through its owner's route, which judges what the generic start cannot (05-tasks OwnerRouteOnly)",
		},
		{
			routes: []string{"TASK-START library.bulk-write-back", "TASK-START metadata.apply-when-scanned",
				"TASK-START metadata.batch-apply-cached", "TASK-START metadata.batch-save"},
			who: []string{"session:editor", "key:editor:every", "key:editor:empty"},
			r0:  'A', flip: 'D', status: 403, code: "tasks.owner_route_only", handler: true,
			why: "the kind starts only through its owner's route, which judges what the generic start cannot (05-tasks OwnerRouteOnly)",
		},
	},
}

// registeredApproveVerifiedMethod: core's approve needs an interactive sign-in,
// or an API key that names the approval scope (taskhttp DefaultVerifiedMethod,
// 05-tasks 5T.3.7). HEAD's v3 approve admitted any key holding the definition's
// approver atom; under the tasks flip an admin or custom-all key is refused
// (403 tasks.verified_method_required) where HEAD's handler failed the bad
// decision (400). The sessions are unchanged.
var registeredApproveVerifiedMethod = diffTable{
	name:     "approve needs a verified method (F5-18 step 5)",
	want:     4,
	wantTwin: 4,
	rows: []diffRow{{
		routes: []string{"TASK-APPROVE repairs.plan"},
		who:    []string{"key:admin:every", "key:admin:empty", "key:custom-all:every", "key:custom-all:empty"},
		r0:     'A', flip: 'D', status: 403, code: "tasks.verified_method_required", handler: true,
		why: "an approval needs an interactive sign-in or a key naming the approval scope (core DefaultVerifiedMethod)",
	}},
}

// registeredApproveRunHidden: core's approve reads the run through the caller's
// view before any other check, and a run the caller may not view is not found
// (404 tasks.run_not_found, 05-tasks), where HEAD's v3 approve answered 403. The
// run exists: the admin session's probe reaches the approver. A refusal either
// way; the class changes (F5-18 step 5).
var registeredApproveRunHidden = diffTable{
	name:     "approve hides a run the caller may not view (F5-18 step 5)",
	want:     21,
	wantTwin: 10,
	rows: []diffRow{{
		routes: []string{"TASK-APPROVE repairs.plan"},
		who: []string{
			"session:editor", "session:viewer", "session:custom-subset", "session:custom-unknown",
			"key:admin:view", "key:admin:settings", "key:admin:users",
			"key:editor:view", "key:editor:settings", "key:editor:users", "key:editor:worker", "key:editor:every", "key:editor:empty",
			"key:viewer:view", "key:viewer:settings", "key:viewer:users", "key:viewer:worker", "key:viewer:every", "key:viewer:empty",
			"key:custom-subset:outside", "key:custom-subset:empty",
		},
		r0: 'D', flip: 'D', r0Class: "denied", status: 404, code: "tasks.run_not_found", handler: true,
		why: "a run the caller may not view is not found (core taskhttp viewable)",
	}},
}

// recordedPrincipals are the principals verdicts.json records on the auth-on boot, in
// its order: everyone but the auth-disabled one (TestRecordedPrincipalsAreTheRecording
// holds the list to the file). The tables that name "every principal" are built from it.
var recordedPrincipals = []string{
	"session:admin", "session:editor", "session:viewer", "session:fp-worker", "session:custom-all", "session:custom-subset", "session:custom-unknown",
	"key:admin:view", "key:admin:settings", "key:admin:users", "key:admin:worker", "key:admin:every", "key:admin:empty",
	"key:editor:view", "key:editor:settings", "key:editor:users", "key:editor:worker", "key:editor:every", "key:editor:empty",
	"key:viewer:view", "key:viewer:settings", "key:viewer:users", "key:viewer:worker", "key:viewer:every", "key:viewer:empty",
	"key:fp-worker:view", "key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:worker", "key:fp-worker:every", "key:fp-worker:empty",
	"key:custom-all:every", "key:custom-all:empty", "key:custom-subset:outside", "key:custom-subset:empty", Anonymous,
}

// except is names without the ones in drop.
func except(names []string, drop ...string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return slices.Contains(drop, n) })
}

// goneUnderIdentityWhy is why each route below answers 410 on the flip.
const goneUnderIdentityWhy = "core owns the account under identity, so HEAD's route refuses with 410 Gone and names core's replacement (internal/server/wire_auth_routes.go: gone()); ruled by the coordinator 2026-11-28 as the designed refusal of a retired route, no access change"

// logoutAnswers200: the principals that R0 answered POST /auth/logout 200 and the flip
// answers 410. R0 answered GET /auth/sessions the same way to every one of them
// (TestRecordedPrincipalsAreTheRecording holds the two recordings equal), and that
// route answers them 410 too. Left out: the five that stage 13 refuses at R0 and on the flip (the
// fp-worker session, the fp-worker keys that hold the worker atom alone, and
// key:admin:worker), the anonymous caller (401 on both), and the three fp-worker keys
// that R0 admitted and the flip refuses (registeredFPWorkerNarrowing: a letter change,
// not a class one).
var logoutAnswers200 = except(recordedPrincipals,
	"session:fp-worker", "key:admin:worker", "key:fp-worker:worker", "key:fp-worker:every", "key:fp-worker:empty",
	"key:fp-worker:view", "key:fp-worker:settings", "key:fp-worker:users", Anonymous)

// goneUnderIdentity builds the table of the five routes that answer 410 under core
// identity where R0 answered an ordinary status with the same letter A: every row is a
// change of class alone (R0 class, then 410), one per route and transition, so the
// letters stay A on both sides and the cells are named by class, not by letter. who is
// the principals the table claims on the boot it belongs to; a route it claims no
// principal of on that boot has no row there.
func goneUnderIdentity(name string, who func(route string) []string, want, wantTwin int) diffTable {
	row := func(route, r0Class string) diffRow {
		return diffRow{
			routes: []string{route}, who: who(route),
			r0: 'A', flip: 'A', status: http.StatusGone, r0Class: r0Class,
			why: goneUnderIdentityWhy,
		}
	}
	var rows []diffRow
	for _, r := range []diffRow{
		row("GET /api/v1/auth/invite/:token", "404"),
		row("POST /api/v1/auth/accept-invite", "4xx"),
		row("POST /api/v1/auth/setup", "4xx"),
		row("POST /api/v1/auth/logout", "2xx"),
		row("GET /api/v1/auth/sessions", "2xx"),
	} {
		if len(r.who) > 0 {
			rows = append(rows, r)
		}
	}
	return diffTable{name: name, want: want, wantTwin: wantTwin, rows: rows}
}

// registeredGoneUnderIdentity: auth-on. 36 principals on each of invite, accept-invite
// and setup, 27 on each of logout and the sessions list (logoutAnswers200); the
// core-native twins of 18 and 14 of them.
var registeredGoneUnderIdentity = goneUnderIdentity(
	"retired identity routes answer 410 under core identity (a change of class, letter A on both sides)",
	func(route string) []string {
		if route == "POST /api/v1/auth/logout" || route == "GET /api/v1/auth/sessions" {
			return logoutAnswers200
		}
		return recordedPrincipals
	},
	3*36+2*27, 3*18+2*14,
)

// updateApplyStateWhy names the one cell the hermetic updater (hermeticOutbound) moved:
// R0 answered session:admin's POST /update/apply 500 where every other principal got
// 400, an answer that depends on the updater's state and on the live GitHub's reply,
// which scripts/r2corpus/record_r0_reach.py:209-210 records as "answered 400 and then
// 500 for one principal". Against the stubbed release lookup the cell answers 400, as
// the other principals' cells do. Neither is a success, so the set of principals the
// route lets through is the same.
const updateApplyStateWhy = "hermetic updater: R0's 500 for this one cell was the updater's state against the live GitHub (record_r0_reach.py:209-210); the stubbed release gives the 400 every other principal got; no principal gains a 2xx"

// aiScansOnTheRouterWhy is why the AI scan routes answer differently from R0.
const aiScansOnTheRouterWhy = "F7-09 stage 4a: the AI scan pipeline runs on books' AI layer over core's router, built whenever books has the layer, and the recorded config gives the router endpoints that serve author review and discovery (ScanReadiness admits); R0's HEAD built no pipeline (its 500 'AI scan pipeline not configured'). The first admin start is accepted (202) and every later start finds that scan running (409); a cancel of the probe's unknown id is a 400. No principal is admitted where R0 refused"

// registeredAIScansOnTheRouter: auth-on, the two AI scan routes for every
// principal R0 admitted there (the first start in the oracle's order is
// session:admin's), and their core-key twins.
var registeredAIScansOnTheRouter = diffTable{
	name:     "ai/scans: R0's 'pipeline not configured' 500 is the router-backed pipeline's answer (a change of class, letter A on both sides)",
	want:     22,
	wantTwin: 14,
	rows: []diffRow{
		{
			routes: []string{"POST /api/v1/ai/scans"}, who: []string{"session:admin"},
			r0: 'A', flip: 'A', status: http.StatusAccepted, r0Class: "5xx", why: aiScansOnTheRouterWhy,
		},
		{
			routes: []string{"POST /api/v1/ai/scans"},
			who: []string{"session:custom-all", "session:custom-subset", "session:editor",
				"key:admin:empty", "key:admin:every", "key:custom-all:empty", "key:custom-all:every",
				"key:custom-subset:empty", "key:editor:empty", "key:editor:every"},
			r0: 'A', flip: 'A', status: http.StatusConflict, r0Class: "5xx", why: aiScansOnTheRouterWhy,
		},
		{
			routes: []string{"POST /api/v1/ai/scans/:id/cancel"},
			who: []string{"session:admin", "session:custom-all", "session:custom-subset", "session:editor",
				"key:admin:empty", "key:admin:every", "key:custom-all:empty", "key:custom-all:every",
				"key:custom-subset:empty", "key:editor:empty", "key:editor:every"},
			r0: 'A', flip: 'A', status: http.StatusBadRequest, r0Class: "5xx", why: aiScansOnTheRouterWhy,
		},
	},
}

// registeredAIScansOnTheRouterAuthOff: the same change for the auth-disabled
// principal, the only one of that boot (its start is the first, so 202).
var registeredAIScansOnTheRouterAuthOff = diffTable{
	name:     "ai/scans: the auth-disabled principal's answers on the router-backed pipeline (a change of class, letter A on both sides)",
	want:     2,
	wantTwin: 0,
	rows: []diffRow{
		{
			routes: []string{"POST /api/v1/ai/scans"}, who: []string{Authoff},
			r0: 'A', flip: 'A', status: http.StatusAccepted, r0Class: "5xx", why: aiScansOnTheRouterWhy,
		},
		{
			routes: []string{"POST /api/v1/ai/scans/:id/cancel"}, who: []string{Authoff},
			r0: 'A', flip: 'A', status: http.StatusBadRequest, r0Class: "5xx", why: aiScansOnTheRouterWhy,
		},
	},
}

// registeredUpdateApplyState: auth-on, one cell, no twin.
var registeredUpdateApplyState = diffTable{
	name:     "update/apply: R0's one 5xx cell is the 400 of its siblings (a change of class, letter A on both sides)",
	want:     1,
	wantTwin: 0,
	rows: []diffRow{{
		routes: []string{"POST /api/v1/update/apply"}, who: []string{"session:admin"},
		r0: 'A', flip: 'A', status: http.StatusBadRequest, r0Class: "5xx",
		why: updateApplyStateWhy,
	}},
}

// registeredGoneUnderIdentityAuthOff: four of the routes for the auth-disabled
// principal, whose R0 answers were 404, 400, 400 and 200. The sessions list is not
// one: R0 refused the auth-disabled principal there (401, HEAD's handler finds no
// user), and the flip refuses it still (goneToAUser keeps that refusal), so the cell
// is R0's letter and in no table (TestReachRegisteredPath_HandlerRefusals holds it).
var registeredGoneUnderIdentityAuthOff = goneUnderIdentity(
	"retired identity routes answer 410 to the auth-disabled principal (a change of class, letter A on both sides)",
	func(route string) []string {
		if route == "GET /api/v1/auth/sessions" {
			return nil
		}
		return []string{Authoff}
	},
	4, 0,
)

// registeredDeletedAtFlip are R0's routes the identity flip deletes (F4-08 spec step
// 3; internal/server routesDeletedAtTheFlip) and F6-03's GET /api/events: no pattern
// matches them and they answer every principal the status listed (404; the legacy
// /api redirect's 301 for GET /api/events). Core's POST /api/core/v1/users/{id}/temp-login and POST
// /api/core/v1/auth/temp-login/consume replace them. No boot judges them, so the
// verdict sweep does not send them (TestRegisteredHarness_DeletedRoutesAreNotRegistered
// holds them to their listed status instead) and the oracle pins them in registeredUnregistered.
//
// The tasks flip (F5-18 step 5; internal/server routesDeletedAtTheTasksFlip)
// deletes HEAD's run and task routes the same way: core's /api/core/v1/tasks
// routes replace them, and runTasks sends R0's task starts and approvals there.
var registeredDeletedAtFlip = append([]unregisteredRoute{
	{"GET /auth/temp-login", http.StatusNotFound, deletedAtFlipWhy},
	{"POST /api/v1/auth/temp-tokens", http.StatusNotFound, deletedAtFlipWhy},
	{"GET /api/events", http.StatusMovedPermanently, "F6-03 deleted hub A and its route: the legacy /api redirect sends every principal to /api/v1/events before any authorization step, and that answers 404 (TestAPIEventsGone); core's GET /api/core/v1/events is the successor"},
}, slices.Concat(registeredDeletedAtTasksFlip, registeredDeletedAtBackupFlip, registeredDeletedAtDiagnosticsFlip, registeredDeletedAtLibraryFlip, registeredDeletedAtPluginsFlip)...)

const deletedAtFlipWhy = "route deleted at the flip, replaced by core's native route (spec step 3)"

// registeredDeletedAtTasksFlip are the 32 routes of the tasks flip's deletion.
var registeredDeletedAtTasksFlip = []unregisteredRoute{
	{"GET /api/v3/ops/defs", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v3/ops/defs/:id", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"POST /api/v3/ops/defs/:id/runs", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v3/ops/runs", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"POST /api/v3/ops/runs", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v3/ops/runs/:id", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v3/ops/runs/:id/rows", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"POST /api/v3/ops/runs/:id/cancel", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"POST /api/v3/ops/runs/:id/approve", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v3/ops/counts", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v3/ops/timeline", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v3/ops/events", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v1/op-defs", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v1/op-defs/:id", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v1/operations/timeline", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v1/operations/events", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v1/operations/v2/:id/logs/download", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v1/operations/v2/:id", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"DELETE /api/v1/operations/v2/:id", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"POST /api/v1/operations/v2/:id/retry", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"POST /api/v1/operations/v2/:id/finish", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"DELETE /api/v1/operations/v2/:id/record", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"POST /api/v1/operations/v2", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"POST /api/v1/operations/pause", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v1/operations/pause", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"POST /api/v1/operations/resume", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v1/tasks", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"POST /api/v1/tasks/:name/run", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"PUT /api/v1/tasks/:name", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"POST /api/v1/maintenance-window/run", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v1/maintenance-window/status", http.StatusNotFound, deletedAtTasksFlipWhy},
	{"GET /api/v1/system/logs", http.StatusNotFound, "route deleted at the tasks flip, replaced by core's GET /api/core/v1/system/logs over the log journal (F5-18 step 5)"},
}

const deletedAtTasksFlipWhy = "route deleted at the tasks flip, replaced by core's /api/core/v1/tasks routes (F5-18 step 5)"

// registeredDeletedAtBackupFlip are the 4 routes of the backup flip's deletion
// (F8-04a): HEAD's gin backup routes are gone and core's /api/core/v1/backups*
// routes replace them. Their owner gate moves with them: POST
// /api/core/v1/backups/{id}/restore is the successor of the recorded owner route
// POST /api/v1/backup/restore and is judged against its owner_set row
// (registered_owner_test.go ownerRecordedRow, reach_tables_test.go reachOwnerSuccessors).
var registeredDeletedAtBackupFlip = []unregisteredRoute{
	{"GET /api/v1/backup/list", http.StatusNotFound, deletedAtBackupFlipWhy},
	{"POST /api/v1/backup/create", http.StatusNotFound, deletedAtBackupFlipWhy},
	{"POST /api/v1/backup/restore", http.StatusNotFound, deletedAtBackupFlipWhy},
	{"DELETE /api/v1/backup/:filename", http.StatusNotFound, deletedAtBackupFlipWhy},
}

const deletedAtBackupFlipWhy = "route deleted at the backup flip, replaced by core's /api/core/v1/backups routes (F8-04a)"

// registeredDeletedAtDiagnosticsFlip are HEAD's diagnostics export start and
// download, deleted when the export went native (F8-04a): core's POST
// /api/core/v1/diagnostics and GET /api/core/v1/diagnostics/{run} replace them,
// and books contributes its sections to core's bundle.
var registeredDeletedAtDiagnosticsFlip = []unregisteredRoute{
	{"POST /api/v1/diagnostics/export", http.StatusNotFound, deletedAtDiagnosticsFlipWhy},
	{"GET /api/v1/diagnostics/export/:operationId/download", http.StatusNotFound, deletedAtDiagnosticsFlipWhy},
}

const deletedAtDiagnosticsFlipWhy = "route deleted at the diagnostics flip, replaced by core's /api/core/v1/diagnostics routes (F8-04a)"

// registeredDeletedAtLibraryFlip are HEAD's filesystem home and browse,
// deleted with the fileops browse service at the F7-09 flip (ruling R20):
// core's GET /api/core/v1/library/browse, operator-only, replaces them.
var registeredDeletedAtLibraryFlip = []unregisteredRoute{
	{"GET /api/v1/filesystem/browse", http.StatusNotFound, deletedAtLibraryFlipWhy},
	{"GET /api/v1/filesystem/home", http.StatusNotFound, deletedAtLibraryFlipWhy},
}

const deletedAtLibraryFlipWhy = "route deleted at the F7-09 flip with the fileops browse service, replaced by core's /api/core/v1/library/browse"

// registeredDeletedAtPluginsFlip are HEAD's /api/v1/plugins routes, deleted
// with internal/plugin and the webhook plugin at the F7-09 flip (ruling R9):
// core's /api/core/v1/integrations/notify instance routes replace them, under
// the same seven scopes the settings atom held.
var registeredDeletedAtPluginsFlip = []unregisteredRoute{
	{"GET /api/v1/plugins", http.StatusNotFound, deletedAtPluginsFlipWhy},
	{"GET /api/v1/plugins/:id", http.StatusNotFound, deletedAtPluginsFlipWhy},
	{"POST /api/v1/plugins/:id/disable", http.StatusNotFound, deletedAtPluginsFlipWhy},
	{"POST /api/v1/plugins/:id/enable", http.StatusNotFound, deletedAtPluginsFlipWhy},
	{"GET /api/v1/plugins/:id/health", http.StatusNotFound, deletedAtPluginsFlipWhy},
	{"PUT /api/v1/plugins/:id/settings", http.StatusNotFound, deletedAtPluginsFlipWhy},
}

const deletedAtPluginsFlipWhy = "route deleted at the F7-09 flip with internal/plugin (R9), replaced by core's /api/core/v1/integrations/notify instance routes"

// unregisteredRoute is an R0 route no registered pattern matches, with the status the
// flip answers every principal and why.
type unregisteredRoute struct {
	route  string
	status int
	why    string
}

// registeredUnregistered are R0 routes no registered pattern matches, with what
// the flip answers every principal. Pinned so a change either way shows.
var registeredUnregistered = append([]unregisteredRoute{
	{"GET /", http.StatusOK, "the SPA index: served by the static handler, public, so no route carries a requirement"},
}, registeredDeletedAtFlip...)

// registeredCanaryNarrowing: the principals whose canary (GET /auth/me) answers
// differently on the flip. The known difference of the 11-22 ruling.
var registeredCanaryNarrowing = map[string][2]int{
	"key:fp-worker:view":     {200, 403},
	"key:fp-worker:settings": {200, 403},
	"key:fp-worker:users":    {200, 403},
}

// ---- counts ----

const (
	registeredR0Routes     = 574
	registeredProbed       = 456 // 505 until the flip deleted GET /auth/temp-login and POST /api/v1/auth/temp-tokens, 503 until the tasks flip deleted 31 run and task routes and GET /api/v1/system/logs, 471 until F6-03 deleted GET /api/events, 470 until the backup flip deleted the 4 gin backup routes, 466 until the diagnostics flip deleted the export start and download , 464 until the F7-09 flip deleted HEAD's filesystem home and browse, 462 until the F7-09 flip deleted the 6 /api/v1/plugins routes (registeredDeletedAtFlip)
	registeredDelegated    = 68
	registeredPrincipals   = 36 // the recorded abk_ keys, sessions and the anonymous caller
	registeredCoreKeys     = 18 // core-native mck_ twins, held to their imported twin's recording
	registeredNoCoreTwin   = 10
	registeredAuthOnCells  = registeredProbed * registeredPrincipals
	registeredAuthOffCells = registeredProbed // one principal over the probed routes
)

// The recorded task starts and approvals, as pseudo-routes.
const (
	registeredTasks     = 236
	registeredApprovals = 1
)

// registeredTasksWithoutKind are R0's recorded task starts whose def core has no
// kind for under the flip, so every principal is answered 404
// tasks.unknown_kind and nothing can start. Pinned so a def that loses its kind
// fails here by name.
var registeredTasksWithoutKind = map[string]string{
	"operations.backfill-legacy-status": "retired at the flip (kindrename.FlipRetired, 05-tasks 5T.8.2 rule 5): books.retired.<id> is a ledger name, never a definition",
	"repairs.plan":                      "the repairs kinds are books.repairs.<fixer>: a start with no fixer_id names no kind (kindrename MarkerRepairsPlan)",
	"repairs.apply":                     "the repairs kinds are books.repairs.<fixer>, and an apply starts only through approve (kindrename MarkerRepairsApply)",
}

// noFingerprintBackend puts the boot where R0's recording was made: with no fpcalc and
// no ffmpeg on PATH. POST /dedup/fingerprint-rescan answers 503 "no fingerprint backend"
// after validating its body (internal/server/fingerprint_rescan.go) and before it
// enqueues anything, so R0's runner recorded 503; on a host that has either tool the
// same handler answers 202 and starts a real operation, so the cell would compare the
// host's tools, not reach, and the oracle would pass or fail by where it runs.
func noFingerprintBackend(t testing.TB) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	// The resolved path is a package global the boot itself also sets (server.go,
	// from the tool registry): put back what this test found, not "".
	prev := fingerprint.SetResolvedFpcalcPath("")
	t.Cleanup(func() { fingerprint.SetResolvedFpcalcPath(prev) })
	if fingerprint.Available() {
		t.Fatal("a fingerprint backend is still found with an empty PATH")
	}
}

// stubGitHubHost and stubRelease are the one outbound endpoint the oracle's boots serve:
// the releases API the updater asks (POST /update/check and /update/apply). R0's
// recording asked the live GitHub, so its update/check cells answered 200 and its
// update/apply cell 500 ("no release asset to apply") or 400, by the run's luck; the
// flip asking it too made the oracle depend on the network and, with 500 or so
// admitted probes a run, on GitHub's unauthenticated rate limit (60 an hour).
const (
	stubGitHubHost    = "api.github.com"
	stubReleasePath   = "/repos/falkcorp/audiobook-organizer/releases/latest"
	stubReleaseAnswer = `{"tag_name":"v99.0.0","html_url":"https://example.test/releases/v99.0.0","body":"Gotham release notes","draft":false,"prerelease":false,"published_at":"2026-01-01T00:00:00Z","assets":[]}`
)

// serveStubbedRelease answers the one release lookup the harness serves and reports
// whether r was it. Both of the harness's local servers (the outbound one below and
// the Access app, which owner boots install as the default transport instead) call
// it, so the updater sees the same release in every boot.
func serveStubbedRelease(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet || r.Host != stubGitHubHost || r.URL.Path != stubReleasePath {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, stubReleaseAnswer)
	return true
}

// backgroundHosts are the hosts a boot reaches for from background work, never from a
// request's answer: operations an admitted probe enqueues (an AI scan's embeddings
// and file uploads, the Open Library dump fetch) and the jobs a boot starts. The
// harness refuses them with a 404 and nothing leaves the machine; no probe's status
// waits for one, which the oracle's own cell comparison would show (a probe that
// answered differently with the lookup refused would be a diff). Any other host is a
// failure of the test.
var backgroundHosts = map[string]string{
	"api.openai.com":  "AI scan and embedding operations",
	"openlibrary.org": "the Open Library dump fetch",
	"archive.org":     "the Open Library dump's mirror",
}

// outboundApp is the harness's stand-in for the network outside it: a local TLS server
// that serves the stubbed release lookup and refuses every other request, recording it.
// A host that is neither the release lookup nor a named background host fails the test
// that installed it, at its end: a real network call from a boot is never a silent pass
// or a flake.
type outboundApp struct {
	srv *httptest.Server
	mu  sync.Mutex
	// refused is every request the server refused, as "METHOD host/path".
	refused []string
	// strayHosts are the hosts of refused that backgroundHosts does not name.
	strayHosts []string
}

func (o *outboundApp) serve(w http.ResponseWriter, r *http.Request) {
	if serveStubbedRelease(w, r) {
		return
	}
	host := strings.ToLower(r.Host)
	o.mu.Lock()
	o.refused = append(o.refused, r.Method+" "+host+r.URL.Path)
	if _, ok := backgroundHosts[host]; !ok {
		o.strayHosts = append(o.strayHosts, host)
	}
	o.mu.Unlock()
	http.Error(w, "the harness serves no such host", http.StatusNotFound)
}

// hermeticOutbound installs an outboundApp as http.DefaultTransport for the test and
// restores it at its end. The updater's client has no transport of its own, so it goes
// through the default one, as core's own clients do; dialTo keeps it an
// *http.Transport, which those clients clone. The Access transport swap of the owner
// boots is the precedent, and nests inside this one.
func hermeticOutbound(t testing.TB) *outboundApp {
	t.Helper()
	o := &outboundApp{}
	o.srv = httptest.NewTLSServer(http.HandlerFunc(o.serve))
	orig := http.DefaultTransport
	http.DefaultTransport = dialTo(o.srv)
	t.Cleanup(func() {
		http.DefaultTransport = orig
		o.srv.Close()
		o.mu.Lock()
		defer o.mu.Unlock()
		if len(o.strayHosts) > 0 {
			t.Errorf("the boot reached for %d outbound requests to hosts the harness neither serves nor names as background work: %v", len(o.strayHosts), slices.Compact(slices.Sorted(slices.Values(o.strayHosts))))
		}
		t.Logf("outbound: %d requests to background hosts refused locally", len(o.refused)-len(o.strayHosts))
	})
	return o
}

// recordedEnvironment puts a boot where R0's recording was made, minus what made it
// flake: no fingerprint backend (noFingerprintBackend) and no network but the one
// stubbed release lookup (hermeticOutbound).
func recordedEnvironment(t testing.TB) {
	t.Helper()
	noFingerprintBackend(t)
	hermeticOutbound(t)
}

// seedRecordedFlags turns on, in the stored settings blob, the two settings R0 was
// recorded with (the row HEAD wrote: a database.Setting whose value is the blob's
// JSON; record_r0_reach.py's BOOT_FLAGS, both boots):
//
//   - deluge_discovery_enabled: GET /deluge/discover and its import answer 403
//     "deluge discovery is disabled" to every principal while it is off, so a corpus
//     with it off compares a setting, not reach.
//   - fingerprint_remote_workers_enabled: the fingerprint worker routes answer 404
//     ahead of the handler while it is off, so a corpus with it off answers every
//     principal stage 13 admits 404 where R0 answered 503 or 400 (its hub is not
//     running, or the empty body is refused), and compares a setting, not reach.
//     The boot's config.Config sets it, but the stored blob wins at boot.
func seedRecordedFlags(ctx context.Context, lr storage.LegacyRange) error {
	blob, err := lr.Get(ctx, []byte("setting:config_blob"))
	if err != nil {
		return fmt.Errorf("read the settings blob: %w", err)
	}
	var row map[string]json.RawMessage
	if err := json.Unmarshal(blob, &row); err != nil {
		return fmt.Errorf("decode the settings row: %w", err)
	}
	var val string
	if err := json.Unmarshal(row["value"], &val); err != nil {
		return fmt.Errorf("decode the settings blob's value: %w", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(val), &fields); err != nil {
		return fmt.Errorf("decode the settings blob: %w", err)
	}
	fields["deluge_discovery_enabled"] = json.RawMessage("true")
	fields["fingerprint_remote_workers_enabled"] = json.RawMessage("true")
	nv, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	if row["value"], err = json.Marshal(string(nv)); err != nil {
		return err
	}
	if blob, err = json.Marshal(row); err != nil {
		return err
	}
	return lr.Set(ctx, []byte("setting:config_blob"), blob)
}

// TestRegisteredReach_Oracle sends R0's recording to the flipped build, route by
// route and principal by principal, and compares each answer with the letter R0
// recorded. One boot per mode.
func TestRegisteredReach_Oracle(t *testing.T) {
	r0 := loadR0Recording(t)
	if len(r0.Routes) != registeredR0Routes {
		t.Fatalf("R0 recorded %d routes, the oracle pins %d", len(r0.Routes), registeredR0Routes)
	}

	t.Run("auth-on", func(t *testing.T) {
		recordedEnvironment(t)
		h := bootRegistered(t, registeredConfig{Seed: seedRecordedFlags})
		var core int
		for _, p := range h.Principals {
			if p.Core {
				core++
			}
		}
		if len(h.Principals) != registeredPrincipals+registeredCoreKeys || core != registeredCoreKeys || len(h.NoCoreTwin) != registeredNoCoreTwin {
			t.Fatalf("the boot has %d principals (%d core keys, %d keys without a twin); the oracle pins %d recorded, %d core keys and %d without a twin",
				len(h.Principals), core, len(h.NoCoreTwin), registeredPrincipals, registeredCoreKeys, registeredNoCoreTwin)
		}
		if len(h.KnownDifferences) != len(registeredCanaryNarrowing) {
			t.Errorf("the boot applied %d canary known differences, the oracle pins %d", len(h.KnownDifferences), len(registeredCanaryNarrowing))
		}
		pass := h.runOracle(r0)
		h.runTasks(r0, pass)

		// Coverage: every R0 route is probed, delegated to ABS, or pinned unregistered.
		if len(pass.probed) != registeredProbed || len(pass.delegated) != registeredDelegated || len(pass.unregistered) != len(registeredUnregistered) {
			t.Errorf("R0's %d routes split into %d probed, %d delegated, %d unregistered; pinned %d, %d, %d",
				len(r0.Routes), len(pass.probed), len(pass.delegated), len(pass.unregistered), registeredProbed, registeredDelegated, len(registeredUnregistered))
		}
		for _, u := range registeredUnregistered {
			got, ok := pass.unregisteredAnswers[u.route]
			if !ok {
				t.Errorf("%s: pinned unregistered, but no principal was sent it (is it registered now?)", u.route)
				continue
			}
			for name, st := range got {
				if st != u.status {
					t.Errorf("%s as %s: the flip answers %d, pinned %d (%s)", u.route, name, st, u.status, u.why)
				}
			}
			if len(got) != registeredPrincipals+registeredCoreKeys {
				t.Errorf("%s: answered for %d principals, want %d", u.route, len(got), registeredPrincipals+registeredCoreKeys)
			}
		}
		sort.Strings(pass.unregistered)
		want := make([]string, 0, len(registeredUnregistered))
		for _, u := range registeredUnregistered {
			want = append(want, u.route)
		}
		sort.Strings(want)
		if !slices.Equal(pass.unregistered, want) {
			t.Errorf("unregistered R0 routes = %v, pinned %v", pass.unregistered, want)
		}

		// A judged route stage 13 does not front is a hole.
		if len(pass.notJudged) > 0 {
			t.Errorf("ErrNotJudged: %d routes need a stage 13 verdict and an anonymous request was not refused by it: %v", len(pass.notJudged), pass.notJudged)
		}
		if len(pass.noVerdict) > 0 {
			t.Errorf("%d probes got no verdict: %v", len(pass.noVerdict), pass.noVerdict)
		}
		if len(pass.canaryDrift) > 0 {
			t.Errorf("a credential changed over its pass, so its D cells prove nothing: %v", pass.canaryDrift)
		}
		if len(pass.logoutLeftSession) > 0 {
			t.Errorf("logout: %v", pass.logoutLeftSession)
		}
		for name, got := range pass.canary {
			rec := pass.recorded[name]
			wantR0, wantFlip := r0.Canary[rec], r0.Canary[rec]
			if k, ok := registeredCanaryNarrowing[name]; ok {
				wantR0, wantFlip = k[0], k[1]
			}
			if wantR0 != r0.Canary[rec] {
				t.Errorf("%s: R0 recorded canary %d, the table says %d", name, r0.Canary[rec], wantR0)
			}
			if got != wantFlip {
				t.Errorf("%s: canary answers %d, want %d", name, got, wantFlip)
			}
		}

		for def, route := range taskButtonRoutes {
			if !slices.ContainsFunc(r0.Routes, func(rt r0Route) bool { return rt.key() == route }) {
				t.Errorf("task %s: its button route %s is not in R0's recording", def, route)
			}
		}
		if !slices.ContainsFunc(r0.Routes, func(rt r0Route) bool { return rt.key() == taskSettingsRoute }) {
			t.Errorf("HEAD's settings start route %s is not in R0's recording", taskSettingsRoute)
		}
		for _, def := range taskSettingsRouteDefs {
			if !slices.ContainsFunc(r0.Tasks, func(tk r0Task) bool { return tk.ID == def }) {
				t.Errorf("task %s: a settings-route def R0 recorded no start of", def)
			}
		}
		for def, why := range registeredTasksWithoutKind {
			if len(pass.noKind[def]) == 0 {
				t.Errorf("task %s: pinned without a kind (%s), but core has one now", def, why)
			}
		}
		for def, got := range pass.noKind {
			if _, ok := registeredTasksWithoutKind[def]; !ok {
				t.Errorf("task %s: core has no kind for it (404 tasks.unknown_kind for %d principals), and it is not pinned", def, len(got))
			}
		}

		diffs, compared := compareToR0(r0, pass)
		if len(r0.Tasks) != registeredTasks || len(r0.Approvals) != registeredApprovals {
			t.Errorf("R0 recorded %d task starts and %d approvals, the oracle pins %d and %d", len(r0.Tasks), len(r0.Approvals), registeredTasks, registeredApprovals)
		}
		t.Logf("compared %d cells (%d route cells pinned)", compared, registeredAuthOnCells)
		tables := []diffTable{registeredFPWorkerNarrowing, registeredRuledNarrowings, registeredMetricsScope, registeredBootstrapRefused, registeredRetiredRotate, registeredGoneUnderIdentity, registeredUpdateApplyState, registeredOwnerRouteOnly, registeredApproveVerifiedMethod, registeredApproveRunHidden, registeredAIScansOnTheRouter}
		h.checkDiffs(t, diffs, tables)
		h.checkR2OnlyLetters(t, r0, false)
		hc, hcStage13 := h.checkHandlerCells(t, pass, false)
		t.Logf("handler cells (auth-on, core-key twins in): %d, of which stage 13 refuses %d", hc, hcStage13)
		t.Logf("auth-on: %d routes probed, %d delegated, %d unregistered, %d cells compared, %d differing",
			len(pass.probed), len(pass.delegated), len(pass.unregistered), compared, len(diffs))
		var five []string
		for k, n := range pass.serverErrors {
			five = append(five, fmt.Sprintf("%s x%d", k, n))
		}
		sort.Strings(five)
		t.Logf("routes with a 5xx behind an admit (%d): %v", len(five), five)
	})

	t.Run("auth-off", func(t *testing.T) {
		recordedEnvironment(t)
		h := bootRegistered(t, registeredConfig{AuthOff: true, Seed: seedRecordedFlags}) // fails unless auth_disabled is true
		pass := h.runOracle(r0)
		if len(pass.noVerdict) > 0 || len(pass.canaryDrift) > 0 {
			t.Fatalf("no verdict: %v; canary drift: %v", pass.noVerdict, pass.canaryDrift)
		}
		diffs, compared := compareToR0(r0, pass)
		h.checkDiffs(t, diffs, []diffTable{registeredAuthOffTightening, registeredBootstrapRefusedAuthOff, registeredGoneUnderIdentityAuthOff, registeredAIScansOnTheRouterAuthOff})
		if compared != registeredAuthOffCells {
			t.Errorf("auth-off compared %d cells, pinned %d", compared, registeredAuthOffCells)
		}
		for _, d := range diffs {
			t.Logf("auth-off difference: %s: %q", d, d.res.excerpt())
		}
		h.checkR2OnlyLetters(t, r0, true)
		hc, hcStage13 := h.checkHandlerCells(t, pass, true)
		t.Logf("handler cells (auth-off): %d, of which stage 13 refuses %d", hc, hcStage13)
		t.Logf("auth-off: %d cells compared, %d differing", compared, len(diffs))
	})
}
