// file: internal/deluge/client.go
// version: 1.5.2
// guid: 9a7b8c6d-0e1f-4a70-b8c5-3d7e0f1b9a99
// last-edited: 2026-12-12
//
// Deluge Web JSON-RPC client (backlog 6.1).
//
// Communicates with Deluge's Web UI at /json using JSON-RPC 2.0.
// Session-based auth via cookie. Supports:
//   - Authentication (auth.login)
//   - Listing torrents (core.get_torrents_status)
//   - Getting single torrent info (core.get_torrent_status)
//   - Moving torrent storage (core.move_storage)
//   - Detail reads (ratio, seed time, files) and removal with data
//
// Reference: https://deluge.readthedocs.io/en/latest/reference/webapi.html
// last-edited: 2026-10-10

package deluge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Client talks to a Deluge Web UI instance via JSON-RPC.
type Client struct {
	baseURL  string
	password string
	client   *http.Client
	mu       sync.Mutex
	authed   bool
	// loginGen counts successful logins, guarded by mu; callAuthed uses it to
	// avoid re-logging in when a concurrent caller already did.
	loginGen uint64
	reqID    atomic.Int64
}

// TorrentStatus holds the fields we care about from Deluge.
type TorrentStatus struct {
	Hash     string  `json:"hash"`
	Name     string  `json:"name"`
	SavePath string  `json:"save_path"`
	State    string  `json:"state"`
	Progress float64 `json:"progress"`
	Label    string  `json:"label"`
	// TotalSize is filled by ListTorrents (and the detail reads); GetTorrent
	// does not request total_size.
	TotalSize int64 `json:"total_size"`
	// TimeAdded is when Deluge was given the torrent, Unix seconds (may be
	// fractional); 0 means unknown. It is requested by the list read as well as
	// the detail read, because a torrent still fetching its metadata looks
	// exactly like one that lost it except for how recently it was added.
	TimeAdded float64 `json:"time_added"`
}

// TorrentFile is one entry of Deluge's `files` status field. Path is relative
// to the torrent's save_path.
type TorrentFile struct {
	Index  int    `json:"index"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Offset int64  `json:"offset"`
}

// TorrentDetail is TorrentStatus plus what a cleanup decision needs. The time
// fields are Unix seconds and may be fractional; 0 means unknown.
type TorrentDetail struct {
	TorrentStatus
	// Ratio is share ratio; Deluge reports -1 when total_done is 0.
	Ratio          float64       `json:"ratio"`
	SeedingTime    int64         `json:"seeding_time"` // seconds
	CompletedTime  float64       `json:"completed_time"`
	IsFinished     bool          `json:"is_finished"`
	Files          []TorrentFile `json:"files"`
	FileProgress   []float64     `json:"file_progress"`
	FilePriorities []int         `json:"file_priorities"`
	TotalDone      int64         `json:"total_done"`
	// PieceLength is the torrent's piece size in bytes; 0 means Deluge did not
	// report it. A piece is the smallest span Deluge verifies, so a hole shorter
	// than one cannot be a stretch of unwritten data.
	PieceLength int64 `json:"piece_length"`
}

// AbsPath returns the on-disk path of one of the torrent's files, on THIS
// host: the save path is mapped through deluge_path_mappings (PathMapper), so
// a container-spelled save path resolves to the file the organizer can open.
func (d TorrentDetail) AbsPath(f TorrentFile) string {
	return filepath.Join(LocalPath(d.SavePath), f.Path)
}

// LocalContentPath is the torrent's top-level content (its single file, or its
// folder) on this host: save_path mapped through deluge_path_mappings, joined
// with the torrent name. It is the only path a torrent whose metadata Deluge
// lost (no file list) still offers.
func (t TorrentStatus) LocalContentPath() string {
	return filepath.Join(LocalPath(t.SavePath), t.Name)
}

// MetadataLost reports a torrent Deluge no longer has the .torrent metadata
// for: it reports no size and (in a detail read) no files. Such a torrent stays
// "Downloading" forever, Deluge never fires its completion (so no label move
// runs), and nothing that reads its file list can match it to a book.
//
// A magnet link Deluge has only just been given also reports no size until the
// swarm has supplied the metadata; FetchingMetadata tells that case apart.
func (t TorrentStatus) MetadataLost() bool { return t.TotalSize <= 0 }

// MetadataFetchGrace is how long after being added a torrent with no size is
// taken to be a magnet still fetching its metadata rather than one that lost it.
// Fetching normally takes seconds to minutes; the torrents Deluge actually lost
// the metadata of were added months ago.
const MetadataFetchGrace = time.Hour

// FetchingMetadata reports a torrent that has no size yet but was added within
// MetadataFetchGrace of now: a fresh magnet, not a metadata-lost torrent. An
// unknown add time (0) never counts, so a torrent is only exempted on evidence.
func (t TorrentStatus) FetchingMetadata(now time.Time) bool {
	if !t.MetadataLost() || t.TimeAdded <= 0 {
		return false
	}
	age := now.Sub(time.Unix(int64(t.TimeAdded), 0))
	return age < MetadataFetchGrace
}

var (
	// ErrTorrentNotFound means Deluge does not know the torrent (already
	// removed), as opposed to Deluge being unreachable.
	ErrTorrentNotFound = errors.New("deluge: torrent not found")
	// ErrRemoveRefused means core.remove_torrent answered false.
	ErrRemoveRefused = errors.New("deluge: remove_torrent refused")
)

type rpcRequest struct {
	Method string `json:"method"`
	Params []any  `json:"params"`
	ID     int64  `json:"id"`
}

type rpcResponse struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// rpcError is a Deluge JSON-RPC error object. call returns it (as *rpcError)
// for server-reported errors only, so transport and decode failures can never
// be mistaken for one.
type rpcError struct {
	Message string `json:"message"`
	Code    int    `json:"code"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("deluge error %d: %s", e.Code, e.Message)
}

// statusError is a decode failure on a 5xx response, so IsTransient can tell a
// failing server from a malformed answer.
type statusError struct {
	Status int
	err    error
}

func (e *statusError) Error() string { return e.err.Error() }
func (e *statusError) Unwrap() error { return e.err }

// IsTransient reports whether err is the kind a retry of the same call can
// outlive: a transport failure (connection refused or reset, a truncated
// body, a timeout), a request that ran past its own
// deadline, or a 5xx answer from a server or proxy in front of the Web UI.
// Everything the Web UI answers deliberately is permanent: an RPC error (an
// unknown torrent, a refused path, a method failure), a 2xx or 4xx body that
// does not decode, ErrTorrentNotFound. A canceled context is not transient:
// the caller stopped the call.
func IsTransient(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var re *rpcError
	if errors.As(err, &re) {
		return false
	}
	var se *statusError
	if errors.As(err, &se) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	// *url.Error implements net.Error for every failure, a bad scheme or a
	// certificate refusal included, so the net layer is read directly. A DNS
	// failure is judged first, by what it says: a failed dial wraps it in a
	// *net.OpError, so the OpError rule below would call an NXDOMAIN transient.
	// Then a dial, read or write error or a timeout.
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return dns.IsTemporary || dns.IsTimeout
	}
	var op *net.OpError
	if errors.As(err, &op) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// Deluge json_api error codes: 1 is NotAuthorizedError, raised before the
// method runs; 4 is the generic method-failure code carrying the traceback text.
const (
	rpcCodeNotAuthenticated = 1
	rpcCodeMethodFailure    = 4
)

// New creates a Deluge Web JSON-RPC client.
// baseURL is the Deluge Web UI URL (e.g. "http://<deluge-host>:8112").
// password is the Web UI password (default: "deluge").
func New(baseURL, password string) (*Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	return &Client{
		baseURL:  baseURL,
		password: password,
		client:   &http.Client{Jar: jar, Timeout: 5 * time.Minute},
	}, nil
}

// callCtx sends a JSON-RPC request and decodes the result. Cancelling ctx (or
// passing its deadline) aborts the request in flight, so a caller can bound a
// round trip far below the client's 5-minute transport timeout; callers with
// no deadline pass context.Background().
func (c *Client) callCtx(ctx context.Context, method string, params ...any) (json.RawMessage, error) {
	if params == nil {
		params = []any{}
	}
	id := c.reqID.Add(1)
	body, _ := json.Marshal(rpcRequest{
		Method: method,
		Params: params,
		ID:     id,
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/json", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("deluge rpc %s: %w", method, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("deluge rpc %s: %w", method, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	var rpcResp rpcResponse
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		derr := fmt.Errorf("decode response: %w (body: %s)", err, string(raw[:min(200, len(raw))]))
		if resp.StatusCode >= http.StatusInternalServerError {
			// A proxy or gateway page in front of the Web UI: the server
			// failed, not the call (IsTransient).
			return nil, &statusError{Status: resp.StatusCode, err: derr}
		}
		return nil, derr
	}
	if rpcResp.Error != nil {
		return nil, rpcResp.Error
	}
	return rpcResp.Result, nil
}

// callAuthed is call plus a one-shot recovery from an expired web session:
// on a "Not authenticated" error it clears the cached login, logs in again and
// replays the request once. It lives outside call because Login holds c.mu and
// itself uses call. auth.login is never replayed.
func (c *Client) callAuthed(method string, params ...any) (json.RawMessage, error) {
	return c.callAuthedCtx(context.Background(), method, params...)
}

// callAuthedCtx is callAuthed bound to ctx (see callCtx).
func (c *Client) callAuthedCtx(ctx context.Context, method string, params ...any) (json.RawMessage, error) {
	c.mu.Lock()
	gen := c.loginGen
	c.mu.Unlock()
	result, err := c.callCtx(ctx, method, params...)
	if err == nil || method == "auth.login" || !isAuthError(err) {
		return result, err
	}
	// Clear the cached login only if nobody has logged in since this request
	// was sent; otherwise a concurrent caller already refreshed the session
	// and Login below is a no-op.
	c.mu.Lock()
	if c.loginGen == gen {
		c.authed = false
	}
	c.mu.Unlock()
	if lerr := c.LoginContext(ctx); lerr != nil {
		return nil, lerr
	}
	return c.callCtx(ctx, method, params...)
}

// isAuthError is true only for a Deluge RPC error with the not-authenticated
// code. Transport and decode errors (including a proxy page whose body happens
// to contain the phrase) are never auth errors.
func isAuthError(err error) bool {
	var re *rpcError
	return errors.As(err, &re) && re.Code == rpcCodeNotAuthenticated
}

// isUnknownTorrentError reports a method-failure RPC error for a torrent id
// Deluge does not hold. torrentmanager raises
// InvalidTorrentError('torrent_id %s not in session.').
func isUnknownTorrentError(err error) bool {
	var re *rpcError
	if !errors.As(err, &re) || re.Code != rpcCodeMethodFailure {
		return false
	}
	m := strings.ToLower(re.Message)
	return strings.Contains(m, "invalidtorrenterror") || strings.Contains(m, "not in session")
}

// NormalizeTorrentID lowercases a torrent id and accepts only a 40 (SHA-1) or
// 64 (SHA-256) character hex string, so an empty or malformed id can never
// reach core.remove_torrent.
func NormalizeTorrentID(s string) (string, error) {
	if n := len(s); n != 40 && n != 64 {
		return "", fmt.Errorf("deluge: invalid torrent id: want 40 or 64 hex characters, got %d characters", n)
	}
	out := strings.ToLower(s)
	for i := 0; i < len(out); i++ {
		ch := out[i]
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return "", errors.New("deluge: invalid torrent id: non-hex character")
		}
	}
	return out, nil
}

// Login authenticates with the Deluge Web UI. Must be called before
// other methods. Idempotent — skips if already authenticated.
func (c *Client) Login() error {
	return c.LoginContext(context.Background())
}

// LoginContext is Login bound to ctx. It holds c.mu for the round trip, so a
// concurrent Login without a deadline can still make this one wait on the
// mutex; ctx bounds only this call's own request.
func (c *Client) LoginContext(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.authed {
		return nil
	}
	result, err := c.callCtx(ctx, "auth.login", c.password)
	if err != nil {
		return fmt.Errorf("auth.login: %w", err)
	}
	var ok bool
	if err := json.Unmarshal(result, &ok); err != nil || !ok {
		return fmt.Errorf("auth.login failed (result: %s)", string(result))
	}
	c.authed = true
	c.loginGen++
	return nil
}

// torrentFields is the standard field set requested from Deluge.
// label comes from the Label plugin; Deluge returns "" if it isn't installed
// or if the torrent has no label — both are safe to ignore.
var torrentFields = []string{"hash", "name", "save_path", "state", "progress", "label", "total_size", "time_added"}

// torrentDetailFields is torrentFields plus the cleanup-decision fields. It is
// built from a copy so the two lists cannot drift.
var torrentDetailFields = append(append([]string{}, torrentFields...),
	"ratio", "seeding_time", "completed_time", "is_finished",
	"files", "file_progress", "file_priorities", "total_done", "piece_length")

// ListTorrents returns all torrents with the standard field set.
func (c *Client) ListTorrents() (map[string]TorrentStatus, error) {
	return c.ListTorrentsContext(context.Background())
}

// ListTorrentsContext is ListTorrents bound to ctx: the login and the status
// call both abort when ctx is done, so a caller on a hot path (the library
// scan) can bound the round trip far below the client's 5-minute transport
// timeout.
func (c *Client) ListTorrentsContext(ctx context.Context) (map[string]TorrentStatus, error) {
	if err := c.LoginContext(ctx); err != nil {
		return nil, err
	}
	result, err := c.callAuthedCtx(ctx, "core.get_torrents_status", map[string]any{}, torrentFields)
	if err != nil {
		return nil, err
	}
	var torrents map[string]TorrentStatus
	if err := json.Unmarshal(result, &torrents); err != nil {
		return nil, fmt.Errorf("decode torrents: %w", err)
	}
	return torrents, nil
}

// ListTorrentsByLabel returns torrents whose label matches the given string
// (case-insensitive). An empty label returns all torrents.
func (c *Client) ListTorrentsByLabel(label string) ([]TorrentStatus, error) {
	all, err := c.ListTorrents()
	if err != nil {
		return nil, err
	}
	label = strings.ToLower(strings.TrimSpace(label))
	out := make([]TorrentStatus, 0, len(all))
	for _, t := range all {
		if label == "" || strings.ToLower(t.Label) == label {
			out = append(out, t)
		}
	}
	return out, nil
}

// ListLabels returns all labels defined in Deluge's Label plugin.
// Returns an empty slice (not an error) if the Label plugin is not installed.
func (c *Client) ListLabels() ([]string, error) {
	if err := c.Login(); err != nil {
		return nil, err
	}
	result, err := c.callAuthed("label.get_labels")
	if err != nil {
		// Label plugin may not be installed — treat as empty list.
		return []string{}, nil
	}
	var labels []string
	if err := json.Unmarshal(result, &labels); err != nil {
		return []string{}, nil
	}
	return labels, nil
}

// GetTorrent returns status for a single torrent by hash.
func (c *Client) GetTorrent(torrentID string) (*TorrentStatus, error) {
	if err := c.Login(); err != nil {
		return nil, err
	}
	fields := []string{"hash", "name", "save_path", "state", "progress"}
	result, err := c.callAuthed("core.get_torrent_status", torrentID, fields)
	if err != nil {
		return nil, err
	}
	var status TorrentStatus
	if err := json.Unmarshal(result, &status); err != nil {
		return nil, fmt.Errorf("decode torrent: %w", err)
	}
	return &status, nil
}

// MoveStorage moves a torrent's data to a new location on disk.
// This is the key integration point for library centralization —
// when a book version is swapped or reorganized, the torrent's
// storage path needs to follow.
func (c *Client) MoveStorage(torrentIDs []string, destPath string) error {
	return c.MoveStorageContext(context.Background(), torrentIDs, destPath)
}

// MoveStorageContext is MoveStorage bound to ctx: the login and the move call
// both abort when ctx is done, and the returned error then wraps ctx's error.
// The client's own timeout (five minutes) is the longest a call without a
// deadline of its own can hang, so a run that calls it passes the run's ctx.
func (c *Client) MoveStorageContext(ctx context.Context, torrentIDs []string, destPath string) error {
	if err := c.LoginContext(ctx); err != nil {
		return err
	}
	_, err := c.callAuthedCtx(ctx, "core.move_storage", torrentIDs, destPath)
	return err
}

// Connected checks whether the Web UI is connected to a daemon.
func (c *Client) Connected() (bool, error) {
	if err := c.Login(); err != nil {
		return false, err
	}
	result, err := c.callAuthed("web.connected")
	if err != nil {
		return false, err
	}
	var connected bool
	_ = json.Unmarshal(result, &connected)
	return connected, nil
}

// GetTorrentDetail returns the detail field set for one torrent. A torrent
// Deluge does not know yields ErrTorrentNotFound.
func (c *Client) GetTorrentDetail(hash string) (*TorrentDetail, error) {
	return c.GetTorrentDetailContext(context.Background(), hash)
}

// GetTorrentDetailContext is GetTorrentDetail bound to ctx: the login and the
// status call both abort when ctx is done, and the returned error then wraps
// ctx's error (context.DeadlineExceeded for a timeout).
func (c *Client) GetTorrentDetailContext(ctx context.Context, hash string) (*TorrentDetail, error) {
	id, err := NormalizeTorrentID(hash)
	if err != nil {
		return nil, err
	}
	if err := c.LoginContext(ctx); err != nil {
		return nil, err
	}
	result, err := c.callAuthedCtx(ctx, "core.get_torrent_status", id, torrentDetailFields)
	if err != nil {
		if isUnknownTorrentError(err) {
			return nil, fmt.Errorf("%w: %s", ErrTorrentNotFound, id)
		}
		return nil, err
	}
	var d TorrentDetail
	if err := json.Unmarshal(result, &d); err != nil {
		return nil, fmt.Errorf("decode torrent detail: %w", err)
	}
	if d.Hash == "" {
		return nil, fmt.Errorf("%w: %s", ErrTorrentNotFound, id)
	}
	return &d, nil
}

const detailChunkSize = 50

// ListTorrentDetails fetches detail for the given hashes, at most 50 per
// request, sorted by hash. Hashes Deluge does not know are silently omitted
// from the result, so callers must compare input against output.
func (c *Client) ListTorrentDetails(hashes []string) ([]TorrentDetail, error) {
	return c.ListTorrentDetailsContext(context.Background(), hashes)
}

// ListTorrentDetailsContext is ListTorrentDetails bound to ctx: the login and
// every chunk's request abort when ctx is done, and the returned error then
// wraps ctx's error, so a caller can bound the whole read far below the
// client's 5-minute transport timeout.
func (c *Client) ListTorrentDetailsContext(ctx context.Context, hashes []string) ([]TorrentDetail, error) {
	ids := make([]string, 0, len(hashes))
	for _, h := range hashes {
		id, err := NormalizeTorrentID(h)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	out := make([]TorrentDetail, 0, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	if err := c.LoginContext(ctx); err != nil {
		return nil, err
	}
	for start := 0; start < len(ids); start += detailChunkSize {
		end := min(start+detailChunkSize, len(ids))
		result, err := c.callAuthedCtx(ctx, "core.get_torrents_status",
			map[string]any{"id": ids[start:end]}, torrentDetailFields)
		if err != nil {
			return nil, err
		}
		var m map[string]TorrentDetail
		if err := json.Unmarshal(result, &m); err != nil {
			return nil, fmt.Errorf("decode torrent details: %w", err)
		}
		for _, d := range m {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hash < out[j].Hash })
	return out, nil
}

// ListTorrentDetailsByLabel resolves the label with the light listing (same
// case-insensitive semantics as ListTorrentsByLabel) and then fetches detail,
// including the file list, only for the matching torrents.
func (c *Client) ListTorrentDetailsByLabel(label string) ([]TorrentDetail, error) {
	light, err := c.ListTorrentsByLabel(label)
	if err != nil {
		return nil, err
	}
	hashes := make([]string, 0, len(light))
	for _, t := range light {
		hashes = append(hashes, t.Hash)
	}
	return c.ListTorrentDetails(hashes)
}

// RemoveTorrent removes a torrent, and its downloaded data when removeData is
// true. A false result is returned as ErrRemoveRefused so a caller that ignores
// the bool still fails closed. It has no production caller until the cleanup
// fixer lands.
func (c *Client) RemoveTorrent(hash string, removeData bool) (bool, error) {
	id, err := NormalizeTorrentID(hash)
	if err != nil {
		return false, err
	}
	if err := c.Login(); err != nil {
		return false, err
	}
	result, err := c.callAuthed("core.remove_torrent", id, removeData)
	if err != nil {
		if isUnknownTorrentError(err) {
			return false, fmt.Errorf("%w: %s", ErrTorrentNotFound, id)
		}
		return false, fmt.Errorf("remove torrent %s: %w", id, err)
	}
	var ok bool
	if err := json.Unmarshal(result, &ok); err != nil {
		return false, fmt.Errorf("remove torrent %s: decode result %s: %w", id, string(result), err)
	}
	if !ok {
		return false, fmt.Errorf("%w: %s", ErrRemoveRefused, id)
	}
	return true, nil
}
