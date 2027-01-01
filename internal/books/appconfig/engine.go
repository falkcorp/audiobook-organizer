// file: internal/books/appconfig/engine.go
// guid: 6c2f8a4d-9e13-4b75-a1c0-d4e7f3b82a59

package appconfig

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/falkcorp/audiobook-organizer/internal/books/configkeys"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/secrets"
)

// Engine is the Facade over the App's core config store. It owns the projection
// of HEAD's flat Config and rebuilds it, through the rename table, whenever a
// core Apply commits.
type Engine struct {
	acc    Store
	tab    *configkeys.RenameTable
	rows   []projRow
	byHead map[string]projRow
	// foldHeads are the HEAD fields written through core's OIDC provider list,
	// and oidcSecret each provider's client-secret key (the entry's reference).
	foldHeads  map[string]bool
	oidcSecret map[string]string
	// below is, for a row whose field holds other rows' fields, their paths:
	// the holder's own value leaves them out.
	below   map[string][][]string
	publish func(config.Config)
	log     *logger.StandardLogger

	// hooks run after every Update commits (OnUpdate); guarded by writeMu.
	hooks []namedHook

	// writeMu serialises Mutate and Update. It is not held by a rebuild, so the
	// OnCommit hook an Apply fires can rebuild while a write waits in Apply.
	writeMu sync.Mutex

	// mu serialises rebuilds and guards the fields below; readers of the
	// projection take the RLock.
	mu         sync.RWMutex
	cur        config.Config
	locks      map[string]string
	unreadable map[string]bool // secret rows whose record cannot be decrypted
	missing    map[string]bool // rows whose canonical key the store does not register
	unrep      map[string]bool // rows whose canonical value HEAD cannot hold
	base       func() config.Config
	gen        atomic.Uint64 // projections published
}

var _ config.Facade = (*Engine)(nil)

type namedHook struct {
	name string
	fn   config.UpdateHook
}

// OnUpdate registers fn to run after every Update that commits, in registration
// order, under the write lock (so a hook sees the projection its Update made and
// two hooks never interleave with another write). name labels its failure in
// UpdateResult.PostCommit. Register before the Engine serves writes.
func (e *Engine) OnUpdate(name string, fn config.UpdateHook) {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	e.hooks = append(e.hooks, namedHook{name, fn})
}

// Store is the slice of the App's core config store the Engine uses. It is
// satisfied by module.ConfigAccess (Deps.Config), which this package may not
// import: only internal/books may, so books hands the value in.
type Store interface {
	Lookup(p coreconfig.Path) (coreconfig.KeyState, bool)
	Apply(ctx context.Context, p coreconfig.Patch, a coreconfig.Actor) (coreconfig.Result, error)
	Generation() uint64
	OnCommit(fn func(gen uint64))
	PassthroughValues() iter.Seq2[coreconfig.Path, coreconfig.OperatorValue]
	Secret(ctx context.Context, name secrets.Name) (secrets.Value, secrets.Meta, error)
	PutSecret(ctx context.Context, name secrets.Name, v secrets.Value, by string) (secrets.Meta, error)
	DeleteSecret(ctx context.Context, name secrets.Name, by string) error
}

// New builds an Engine over acc. publish receives every projection (production:
// config.Project); a nil publish keeps the projection to the Engine alone, which
// is what a test of the Engine wants.
func New(acc Store, publish func(config.Config), opts ...Option) *Engine {
	e := &Engine{acc: acc, publish: publish, log: logger.New("appconfig"),
		locks: map[string]string{}, unreadable: map[string]bool{}, missing: map[string]bool{}, unrep: map[string]bool{}}
	for _, o := range opts {
		o(e)
	}
	tab := configkeys.Table()
	rows := plan(tab)
	byHead := make(map[string]projRow, len(rows))
	for _, p := range rows {
		byHead[p.row.Head] = p
	}
	e.tab, e.rows, e.byHead = tab, rows, byHead
	e.foldHeads, e.oidcSecret = map[string]bool{}, map[string]string{}
	for i := range tab.Rows {
		r := &tab.Rows[i]
		if foldsIntoOIDC(r) && hasField(strings.Split(r.Head, ".")) {
			e.foldHeads[r.Head] = true
		}
		for _, id := range []string{"github", "google"} {
			if r.Head == "oauth_"+id+"_client_secret" {
				for _, t := range r.Targets {
					if t.Kind == configkeys.TargetSecret {
						e.oidcSecret[id] = t.Path
					}
				}
			}
		}
	}
	e.below = map[string][][]string{}
	for _, p := range rows {
		for _, q := range rows {
			if len(q.segs) > len(p.segs) && slices.Equal(q.segs[:len(p.segs)], p.segs) {
				e.below[p.row.Head] = append(e.below[p.row.Head], q.segs)
			}
		}
	}
	return e
}

// Start projects once and then re-projects on every commit: after Start the
// Engine is current. It returns the first projection's error; later failures
// are logged and leave the previous projection in place.
func (e *Engine) Start(ctx context.Context) error {
	if err := e.Rebuild(ctx); err != nil {
		return err
	}
	e.acc.OnCommit(func(uint64) {
		if err := e.Rebuild(context.WithoutCancel(ctx)); err != nil {
			e.log.Error("appconfig: re-projecting the config after a commit failed; the previous projection stays: %s", logger.SanitizeLogErr(err))
		}
	})
	return nil
}

// projRow is one rename-table row the projection reads: where its value is
// stored and which HEAD field it fills.
type projRow struct {
	row    *configkeys.Row
	segs   []string // Head split into the JSON path of the field
	target configkeys.Target
	kind   rowKind
}

// rowKind says how a row is read and written when it is not a plain key.
type rowKind uint8

const (
	// kindKey is an ordinary row: one key, one secret or a passthrough.
	kindKey rowKind = iota
	// kindFold is an oauth_* field that lives inside core's OIDC provider list
	// (projectFolds reads it, FoldOIDC writes it).
	kindFold
	// kindMember is a row stored as a member of a registered map-valued key
	// (core.tasks.windows.nightly.start): read by decoding the whole map, written
	// by merging the member into it (configkeys.MemberOf, WithMember).
	kindMember
)

// plan lists the rows the projection reads, in table order. A row is read when
// it names a field of Config (not a container, a removed key, a process name or
// a map/array element) and a concrete canonical location of class k, s or o. The
// fold rows have their own reader. The class-i fields are not HEAD's any more:
// M6 moved them to the library and integrations stores at the F7-09 flip and
// they left Config, so neither they nor a row nested under one (the Deluge
// password inside download_client) is projected.
func plan(tab *configkeys.RenameTable) []projRow {
	var out []projRow
	var inputs []string
	for i := range tab.Rows {
		if r := &tab.Rows[i]; r.Class == configkeys.ClassInput {
			inputs = append(inputs, r.Head)
		}
	}
	underInput := func(head string) bool {
		for _, h := range inputs {
			if head == h || strings.HasPrefix(head, h+".") {
				return true
			}
		}
		return false
	}
	for i := range tab.Rows {
		r := &tab.Rows[i]
		if r.Container || r.Removed || r.Process || strings.ContainsAny(r.Head, "[]<>") {
			continue
		}
		if r.Class == configkeys.ClassInput || underInput(r.Head) {
			continue
		}
		var want func(configkeys.Target) bool
		switch r.Class {
		case configkeys.ClassKey:
			want = func(t configkeys.Target) bool {
				return t.Kind == configkeys.TargetKey || t.Kind == configkeys.TargetMember
			}
		case configkeys.ClassSecret:
			want = func(t configkeys.Target) bool { return t.Kind == configkeys.TargetSecret }
		case configkeys.ClassEnv:
			want = func(t configkeys.Target) bool {
				return t.Kind == configkeys.TargetKey || t.Kind == configkeys.TargetPassthrough
			}
		default:
			continue
		}
		if r.Class == configkeys.ClassKey && foldsIntoOIDC(r) && !hasKeyTarget(r) {
			// A field only the provider list stores: no key of its own.
			if segs := strings.Split(r.Head, "."); hasField(segs) {
				out = append(out, projRow{row: r, segs: segs, kind: kindFold})
			}
			continue
		}
		for _, t := range r.Targets {
			if want(t) && concrete(t.Path) {
				pr := projRow{row: r, segs: strings.Split(r.Head, "."), target: t}
				if t.Kind == configkeys.TargetMember {
					pr.kind = kindMember
				}
				out = append(out, pr)
				break
			}
		}
	}
	// Holders before the rows inside them, so a nested row's value is the last
	// word on its field.
	slices.SortStableFunc(out, func(a, b projRow) int { return len(a.segs) - len(b.segs) })
	return out
}

// concrete reports whether a target path names one key: no wildcard, placeholder
// or list syntax.
func concrete(p string) bool { return p != "" && !strings.ContainsAny(p, "*<>[] ,") }

// Rebuild projects the store into Config and publishes it. It is serialised,
// so two commits' rebuilds never publish out of order.
func (e *Engine) Rebuild(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.rebuildLocked(ctx)
}

func (e *Engine) rebuildLocked(ctx context.Context) error {
	p, err := e.project(ctx)
	if err != nil {
		return err
	}
	e.cur, e.locks, e.unreadable, e.missing, e.unrep = p.cfg, p.locks, p.unreadable, p.missing, p.unrep
	e.gen.Add(1)
	if e.publish != nil {
		e.publish(p.cfg)
	}
	return nil
}

// projection is one build of the Config and what it learned on the way.
type projection struct {
	cfg        config.Config
	locks      map[string]string
	unreadable map[string]bool // secrets that cannot be decrypted
	missing    map[string]bool // rows whose key the store does not register
	unrep      map[string]bool // rows whose canonical value HEAD cannot hold
}

// project reads every projected row and builds the Config: the base (what no row
// stores), the rows in table order (holders first), then the two folds.
func (e *Engine) project(ctx context.Context) (*projection, error) {
	out := &projection{locks: map[string]string{}, unreadable: map[string]bool{}, missing: map[string]bool{}, unrep: map[string]bool{}}
	if e.base != nil {
		out.cfg = e.base()
	}
	pass := maps.Collect(e.acc.PassthroughValues())
	set := func(head string, val json.RawMessage) error {
		f, ok := fieldAt(&out.cfg, strings.Split(head, "."))
		if !ok {
			return fmt.Errorf("appconfig: row %s names no field of Config", head)
		}
		if err := decodeHEADField(f, val); err != nil {
			// Names the row, the type it needs and the JSON kind it got: never
			// the value (a secret field's value reaches this path, and the text
			// goes to the boot journal, config check and an Update's error), and
			// not err's text either: a json decode error can quote the value it
			// refused (a number literal), and a field type with its own decoder
			// can quote anything.
			return fmt.Errorf("appconfig: row %s: the value is a JSON %s, which does not fit %s", head, jsonKind(val), f.Type())
		}
		return nil
	}
	// A canonical value one HEAD row cannot hold may be held by another row
	// naming the same canonical path (a Shared pair: bootstrap_key_ttl and
	// bootstrap_key_ttl_days both name core.auth.bootstrap.key_ttl, and the
	// default 8h is no whole number of days). The value reaches HEAD's Config
	// through that sibling, so nothing is lost: only a value no row naming
	// the path can hold is reported (heldBy, notHeld after the loop).
	heldBy := map[string]bool{}
	type unheldRow struct {
		head, path string
		err        error
	}
	var notHeld []unheldRow
	for _, p := range e.rows {
		if p.kind != kindKey && p.kind != kindMember {
			continue // projectFolds reads these
		}
		val, by, state, rerr := e.read(ctx, p, pass)
		switch {
		case errors.Is(rerr, configkeys.ErrNotRepresentable):
			notHeld = append(notHeld, unheldRow{head: p.row.Head, path: p.target.Path, err: rerr})
			continue
		case errors.Is(rerr, configkeys.ErrNotApplicable):
			continue // never stored: the base holds it
		case rerr != nil:
			return nil, fmt.Errorf("appconfig: row %s: %w", p.row.Head, rerr)
		}
		switch state {
		case readMissing:
			out.missing[p.row.Head] = true
			continue
		case readUnreadable:
			out.unreadable[p.row.Head] = true
			continue
		case readUnset:
			continue
		}
		if by != "" {
			out.locks[p.row.Head] = by
		}
		if err := set(p.row.Head, val); err != nil {
			return nil, err
		}
		heldBy[p.target.Path] = true
	}
	for _, u := range notHeld {
		if heldBy[u.path] {
			e.log.Debug("appconfig: %s cannot hold %s's value (%s); another setting naming it holds it", u.head, u.path, logger.SanitizeLogErr(u.err))
			continue
		}
		e.noteUnrepresentable(out, u.head, u.err)
	}
	if err := e.projectFolds(out, set); err != nil {
		return nil, err
	}
	return out, nil
}

// oidcProvidersKey is the list key whose entries fold several HEAD fields (the
// rows with a fold target): core's OIDC providers, which M2 writes and the
// Engine reads and writes.
const oidcProvidersKey = "core.auth.oidc.providers"

// projectFolds unfolds the OIDC providers into the oauth_* fields, with the
// inverse function of M2's planner (configkeys.UnfoldOIDC).
func (e *Engine) projectFolds(out *projection, set func(string, json.RawMessage) error) error {
	if st, ok := e.acc.Lookup(oidcProvidersKey); !ok {
		out.missing["oauth_enabled"] = true
	} else if len(st.Effective) > 0 {
		heads, err := configkeys.UnfoldOIDC(st.Effective)
		switch {
		case errors.Is(err, configkeys.ErrNotRepresentable):
			e.noteUnrepresentable(out, "oauth_enabled", err)
		case err != nil:
			return fmt.Errorf("appconfig: %s: %w", oidcProvidersKey, err)
		default:
			for _, h := range slices.Sorted(maps.Keys(heads)) {
				if err := set(h, heads[h]); err != nil {
					return err
				}
				if st.LockedBy != "" {
					out.locks[h] = st.LockedBy
				}
			}
		}
	}
	return nil
}

// noteUnrepresentable records a row whose canonical value HEAD cannot hold: the
// field keeps its base value and the fault is logged once per rebuild. The
// operator wrote something core accepts; refusing to publish any projection over
// it would freeze every other setting.
//
// A schedule with a time of day or a cron line is no fault: core's scheduler runs
// it from the canonical value, so it is information, not an error on every start.
func (e *Engine) noteUnrepresentable(out *projection, head string, err error) {
	out.unrep[head] = true
	if errors.Is(err, configkeys.ErrClockSchedule) {
		e.log.Info("appconfig: %s runs at the saved times; its interval setting keeps its default", head)
		return
	}
	e.log.Error("appconfig: %s: %s; the setting keeps its default until the value is one HEAD can hold", head, logger.SanitizeLogErr(err))
}

// Unrepresentable lists the settings whose canonical value HEAD cannot hold,
// sorted.
func (e *Engine) Unrepresentable() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return slices.Sorted(maps.Keys(e.unrep))
}

// readState is what read found.
type readState int

const (
	readOK readState = iota
	readUnset
	readMissing
	readUnreadable
)

// read returns the value of one row as HEAD's JSON for its field, and the lock
// reason of its canonical key.
func (e *Engine) read(ctx context.Context, p projRow, pass map[coreconfig.Path]coreconfig.OperatorValue) (json.RawMessage, string, readState, error) {
	t := p.target
	switch t.Kind {
	case configkeys.TargetSecret:
		// A passthrough secret's path is no registered key, so core hands the
		// operator's value (env, or the config file) to the integrations and not to
		// the secret store, and the store never learns of it. HEAD read the same
		// environment into its own settings (DELUGE_WEB_PASSWORD, OPENAI_API_KEY),
		// so the operator's value is the effective one here and locks the setting,
		// as it did.
		if t.Passthrough {
			if ov, ok := pass[coreconfig.Path(t.Path)]; ok {
				return ov.Value, ov.By, readOK, nil
			}
		}
		v, meta, err := e.acc.Secret(ctx, secrets.Name(t.Path))
		switch {
		case errors.Is(err, secrets.ErrNotSet):
			return nil, "", readUnset, nil
		case errors.Is(err, secrets.ErrKeyUnavailable), errors.Is(err, secrets.ErrCorrupt), meta.Err != nil:
			return nil, "", readUnreadable, nil
		case err != nil:
			return nil, "", readOK, err
		}
		raw, merr := json.Marshal(v.Reveal())
		return raw, secretLock(meta), readOK, merr
	case configkeys.TargetPassthrough:
		ov, ok := pass[coreconfig.Path(t.Path)]
		if !ok {
			return nil, "", readUnset, nil
		}
		out, err := configkeys.Unconvert(t, ov.Value)
		if err == nil {
			out, err = passthroughTyped(p.row.Head, t.Path, ov.By, out)
		}
		return out, ov.By, readOK, err
	case configkeys.TargetMember:
		st, ok := e.acc.Lookup(coreconfig.Path(t.Map))
		if !ok {
			return nil, "", readMissing, nil
		}
		raw, has, err := configkeys.MemberOf(st.Effective, strings.TrimPrefix(t.Path, t.Map+"."))
		if err != nil {
			return nil, "", readOK, err
		}
		if !has {
			return nil, "", readUnset, nil
		}
		out, err := configkeys.Unconvert(t, raw)
		return out, st.LockedBy, readOK, err
	default:
		st, ok := e.acc.Lookup(coreconfig.Path(t.Path))
		if !ok {
			return nil, "", readMissing, nil
		}
		out, err := configkeys.Unconvert(t, st.Effective)
		return out, st.LockedBy, readOK, err
	}
}

// secretLock is the lock reason of a secret an operator layer supplies.
func secretLock(m secrets.Meta) string {
	if m.Source == secrets.SourceEnv {
		return "env"
	}
	return ""
}

// own is the field of cfg that p's row stores, with the fields of the rows
// inside it zeroed on a private copy of cfg.
func (e *Engine) own(cfg config.Config, p projRow) (reflect.Value, bool) {
	for _, segs := range e.below[p.row.Head] {
		if f, ok := fieldAt(&cfg, segs); ok {
			f.SetZero()
		}
	}
	return fieldAt(&cfg, p.segs)
}

// Snapshot is the projection as a value copy.
func (e *Engine) Snapshot() config.Config {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.cur
}

// Missing lists the rows whose canonical key the core store does not register,
// sorted: a wiring fault (the table names a key no section declares), reported
// here and by the oracle test rather than projected as a silent zero.
func (e *Engine) Missing() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return slices.Sorted(maps.Keys(e.missing))
}

// Generation counts published projections.
func (e *Engine) Generation() uint64 { return e.gen.Load() }

// Locks is every locked HEAD setting with what locks it.
func (e *Engine) Locks() map[string]string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return maps.Clone(e.locks)
}

// View is GET /api/v1/config's content: every projected row, ordered by name,
// at one generation. A secret carries its record's metadata and never a value.
func (e *Engine) View() config.View {
	e.mu.RLock()
	cur, locks, unreadable, gen := e.cur, maps.Clone(e.locks), maps.Clone(e.unreadable), e.gen.Load()
	e.mu.RUnlock()
	keys := make([]config.KeyView, 0, len(e.rows))
	for _, p := range e.rows {
		kv := config.KeyView{Name: p.row.Head, Class: config.KeyClass(p.row.Class), LockedBy: locks[p.row.Head], Admin: p.row.Admin}
		// Default-deny: a Value only for a field HEAD's GET serialised (exposed).
		// The environment-only fields (json:"-") keep their name, class and lock
		// so the page can say they are set by the operator, and never their value
		// or, for a secret, its metadata.
		shown := exposed(p.segs)
		switch {
		case p.target.Kind == configkeys.TargetSecret:
			// A secret HEAD's GET never returned (json:"-") shows not even whether
			// it is set or its fingerprint.
			if shown {
				kv.Secret = e.secretMeta(p, unreadable[p.row.Head])
			}
		default:
			if f, ok := e.own(cur, p); ok && shown {
				if raw, err := json.Marshal(f.Interface()); err == nil {
					kv.Value = raw
				}
			}
			if st, ok := e.acc.Lookup(coreconfig.Path(e.keyOf(p))); ok {
				kv.RestartPending = st.Pending
			}
		}
		keys = append(keys, kv)
	}
	slices.SortFunc(keys, func(a, b config.KeyView) int { return strings.Compare(a.Name, b.Name) })
	return config.View{Generation: gen, Keys: keys}
}

// secretMeta is a secret row's SecretMeta: from the key's own metadata when the
// store registers it, from the secret store when it does not.
func (e *Engine) secretMeta(p projRow, unreadable bool) *config.SecretMeta {
	name := secrets.Name(p.target.Path)
	if st, ok := e.acc.Lookup(coreconfig.Path(p.target.Path)); ok && st.Secret != nil {
		return toSecretMeta(*st.Secret, unreadable)
	}
	_, meta, err := e.acc.Secret(context.Background(), name)
	if err != nil && !errors.Is(err, secrets.ErrNotSet) && meta.Name == "" {
		return &config.SecretMeta{Unreadable: true}
	}
	return toSecretMeta(meta, unreadable)
}

func toSecretMeta(m secrets.Meta, unreadable bool) *config.SecretMeta {
	return &config.SecretMeta{Set: m.Set, Source: sourceName(m.Source), UpdatedAt: m.UpdatedAt,
		Fingerprint: m.Fingerprint, Unreadable: unreadable || m.Err != nil}
}

// sourceName is a secret source as the settings page shows it.
func sourceName(s secrets.Source) string {
	switch s {
	case secrets.SourceStored:
		return "stored"
	case secrets.SourceEnv:
		return "env"
	}
	return ""
}

// hasField reports whether Config has a field at segs.
func hasField(segs []string) bool {
	var c config.Config
	_, ok := fieldAt(&c, segs)
	return ok
}

// foldsIntoOIDC reports whether a row is one of the HEAD fields that live in
// core's OIDC provider list (a fold target of that list).
func foldsIntoOIDC(r *configkeys.Row) bool {
	for _, t := range r.Targets {
		if t.Kind == configkeys.TargetFold && t.List == oidcProvidersKey {
			return true
		}
	}
	return false
}

// hasKeyTarget reports whether a row also has an ordinary key of its own (the
// allow-list: M2 writes it to the Cloudflare Access key besides the fold).
func hasKeyTarget(r *configkeys.Row) bool {
	for _, t := range r.Targets {
		if t.Kind == configkeys.TargetKey && concrete(t.Path) {
			return true
		}
	}
	return false
}

// keyOf is the core key a row's value is stored in: its own target, or the list
// a fold row lives in.
func (e *Engine) keyOf(p projRow) string {
	switch p.kind {
	case kindFold:
		return oidcProvidersKey
	case kindMember:
		return p.target.Map
	}
	return p.target.Path
}

// scalarText is the literal text of a JSON number or boolean, and false for any
// other JSON value.
// decodeHEADField sets HEAD's field f from a canonical JSON value, as the
// projection builds Config: a plain decode, except that HEAD holds some
// operator values as the text its environment gave (LOGIN_SATURATED_RATE "2")
// where core types the key (a number), and the number's own text is the value
// HEAD would have held. validateCandidate builds its candidate with the same
// rule, so it judges the Config the write would really produce.
func decodeHEADField(f reflect.Value, val json.RawMessage) error {
	err := json.Unmarshal(val, f.Addr().Interface())
	if err == nil {
		return nil
	}
	if text, ok := scalarText(val); ok && f.Kind() == reflect.String {
		f.SetString(text)
		return nil
	}
	return err
}

// jsonKind names the kind of JSON value raw holds (object, array, string,
// number, boolean, null), for a message that must not quote the value.
func jsonKind(raw json.RawMessage) string {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 {
		return "value (empty)"
	}
	switch b[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	}
	return "number"
}

func scalarText(raw json.RawMessage) (string, bool) {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return "", false
	}
	switch v.(type) {
	case float64, bool:
		return string(bytes.TrimSpace(raw)), true
	}
	return "", false
}

// passthroughTyped types a passthrough value for HEAD's field. Config owns no
// type for a passthrough path, so an environment value reaches the projection
// as the text it was given, a JSON string ("587" for
// ABO_INTEGRATIONS_NOTIFY_EMAIL_PORT). The integration that owns the field
// types it by its schema (core/integrations coerce); the projection applies
// the same rule to HEAD's field: a JSON string bound for an int, float or bool
// field is read as that number or boolean, and text that is neither refuses,
// naming the row, the key and the layer, never the value. Any other value is
// returned as given.
func passthroughTyped(head, path, by string, raw json.RawMessage) (json.RawMessage, error) {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return raw, nil
	}
	f, ok := fieldAt(&config.Config{}, strings.Split(head, "."))
	if !ok {
		return raw, nil
	}
	text = strings.TrimSpace(text)
	switch f.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s (%s, set by %s) is not a whole number", path, head, by)
		}
		return json.RawMessage(strconv.FormatInt(n, 10)), nil
	case reflect.Float32, reflect.Float64:
		n, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, fmt.Errorf("%s (%s, set by %s) is not a number", path, head, by)
		}
		return json.RawMessage(strconv.FormatFloat(n, 'g', -1, 64)), nil
	case reflect.Bool:
		b, err := strconv.ParseBool(text)
		if err != nil {
			return nil, fmt.Errorf("%s (%s, set by %s) is not true or false", path, head, by)
		}
		return json.RawMessage(strconv.FormatBool(b)), nil
	}
	return raw, nil
}
