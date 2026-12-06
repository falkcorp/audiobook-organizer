// file: scripts/r2corpus/shapedr2/units.go
// version: 0.1.0
// guid: a07d3f81-5c26-4e94-83b0-2f1e6c9d7a45
// last-edited: 2026-11-28

//go:build r2corpus_shaped_r2

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Roles of the ids a clone owns.
const (
	rEntry = iota // an activity entry's ULID
	rOp           // an operation's ULID
	rTrace
	rSpan
	rDef    // an operation's definition id, quoted
	rPlugin // an operation's plugin, quoted
	rName   // a plan row's name
	nRoles
)

// params are the values one clone writes where its template held its own.
type params struct {
	ids     [nRoles]string
	num     int64
	newBase int64 // UnixNano the unit's clock starts at
}

// urow is one row of a unit. A nil key is built by the caller (children).
type urow struct {
	fam int
	key *tmpl
	val tmpl
}

// unit is an entity group of the fixture: the rows that one entity owns, with
// the slots a clone rewrites and the clock they share. A clone shifts every clock
// token by one delta, so the group keeps its internal ordering and spacing.
type unit struct {
	slots []slot
	rows  []urow
	evts  []urow // an operation's event history, in order (prefix-cloned)
	base  int64  // the unit's earliest clock token, UnixNano

	// Operations and entries.
	id, def, plugin, state string
	hasOp                  bool   // an entry that carries an operation
	opDef                  string // such an entry's operation's definition
	tier                   string // an entry's tier
}

// fill computes the replacement for every slot of the unit.
func (u *unit) fill(vals []string, p *params) []string {
	if cap(vals) < len(u.slots) {
		vals = make([]string, len(u.slots))
	}
	vals = vals[:len(u.slots)]
	delta := p.newBase - u.base
	for i, s := range u.slots {
		switch s.kind {
		case kRole:
			vals[i] = p.ids[s.role]
		case kT20:
			vals[i] = fmt.Sprintf("%020d", s.ns+delta)
		case kRFC:
			vals[i] = time.Unix(0, s.ns+delta).UTC().Format(time.RFC3339Nano)
		case kNum:
			vals[i] = strconv.FormatInt(p.num, 10)
		}
	}
	return vals
}

// finish adds the clock tokens of every row (keys and values, events too) to the
// unit's slots, sets its base, and compiles the rows.
func (u *unit) finish(raws []urowRaw, evts []urowRaw) {
	var all []byte
	for _, r := range raws {
		all = append(append(all, r.key...), '\n')
		all = append(append(all, r.val...), '\n')
	}
	for _, r := range evts {
		all = append(append(all, r.key...), '\n')
		all = append(append(all, r.val...), '\n')
	}
	t20, rfc := clockTokens(all)
	u.slots = append(u.slots, t20...)
	u.slots = append(u.slots, rfc...)
	u.base = 0
	for _, s := range u.slots {
		if (s.kind == kT20 || s.kind == kRFC) && (u.base == 0 || s.ns < u.base) {
			u.base = s.ns
		}
	}
	mk := func(r urowRaw) urow {
		row := urow{fam: r.fam, val: compile(r.val, u.slots, padOf(r.fam))}
		if r.key != nil {
			k := compile(r.key, u.slots, "")
			row.key = &k
		}
		return row
	}
	for _, r := range raws {
		u.rows = append(u.rows, mk(r))
	}
	for _, r := range evts {
		u.evts = append(u.evts, mk(r))
	}
}

type urowRaw struct {
	fam      int
	key, val []byte
}

var (
	idRE    = regexp.MustCompile(`"id":(\d{15,})`)
	traceRE = regexp.MustCompile(`"trace_id":"([0-9A-Z]{26})"`)
	spanRE  = regexp.MustCompile(`"span_id":"([0-9A-Z]{26})"`)
)

// famOf resolves a prefix to its table index; a prefix the table lacks is a
// programming error caught at start.
func famOf(prefix string) int {
	i, ok := famIndex[prefix]
	if !ok {
		panic("families.go has no family " + prefix)
	}
	return i
}

// seedUnits is everything cloned out of the fixture.
type seedUnits struct {
	entries  []*unit                // activity entries, in key order
	ops      []*unit                // terminal operations (cloneable)
	allOps   map[string]*unit       // every fixture operation by id (entries read its def)
	states   []*unit                // opv2:state: rows
	ckpts    []*unit                // opv3:ckpt: rows
	logs     []*unit                // opv2:log: rows (value templates)
	errs     []*unit                // opv2:err: rows
	rowPairs []rowPair              // opv2:row: and opv2:rowix: pairs
	window   struct{ lo, hi int64 } // fixture entries' clock window
	opWindow struct{ lo, hi int64 } // fixture operations' clock window
	maxEntry int64                  // largest activity id in the fixture
	// skipped are the fixture keys of the rows that kept a would-be template out
	// of its pool because they are torn (tornJSON): the R2 fixture plants a
	// half-written opv3:run: value on purpose, and cloning it would multiply a
	// corruption P1 does not have. Every pool is guarded (entries, operations,
	// states, checkpoints, logs, errors, plan rows). One key per skipped
	// template, sorted.
	skipped []string
}

type rowPair struct {
	dir   string // key prefix before the row name, "plan/"
	row   unit   // one row, slot rName
	rowix []byte // the rowix: value, copied verbatim
}

var terminalStates = map[string]bool{"succeeded": true, "failed": true, "canceled": true, "dropped": true}

func buildSeed(fx *fixture) (*seedUnits, error) {
	s := &seedUnits{allOps: map[string]*unit{}}
	if err := s.buildOps(fx); err != nil {
		return nil, err
	}
	if err := s.buildEntries(fx); err != nil {
		return nil, err
	}
	if err := s.buildOpChildren(fx); err != nil {
		return nil, err
	}
	sort.Strings(s.skipped)
	if err := s.checkNamespace(); err != nil {
		return nil, err
	}
	return s, nil
}

// checkNamespace refuses a source store that already holds an ID of the shape
// ulid() generates: the clones would be written over it (or the store is a
// previous run's output, whose rows must not be templates for a second one). A
// real ID carries random bits in its tail; a generated one carries a role in the
// tail's top 16 bits and a small counter in its low 64, which a random tail
// matches with probability 2^-24 or less.
func (s *seedUnits) checkNamespace() error {
	var units []*unit
	units = append(units, s.entries...)
	units = append(units, s.ops...)
	units = append(units, s.states...)
	units = append(units, s.ckpts...)
	for _, u := range s.allOps {
		units = append(units, u)
	}
	for _, u := range units {
		for _, sl := range u.slots {
			if sl.kind == kRole && isGeneratedID(sl.lit) {
				return fmt.Errorf("the source store already holds %q, an ID of the shape the generator writes: refusing to grow it over its own output", sl.lit)
			}
		}
	}
	return nil
}

// isGeneratedID reports a 26-character Crockford ULID whose 80-bit tail is a
// role (0xA000+r) over a counter below 2^40, as ulid() writes it.
func isGeneratedID(id string) bool {
	if len(id) != 26 {
		return false
	}
	var hi, lo uint64
	for i := 10; i < 26; i++ {
		c := strings.IndexByte(crock, id[i])
		if c < 0 {
			return false
		}
		hi = hi<<5 | lo>>59
		lo = lo<<5 | uint64(c)
	}
	hi &= 0xffff
	return hi >= 0xA000 && hi < 0xA000+nRoles && lo < 1<<40
}

func (s *seedUnits) buildEntries(fx *fixture) error {
	type memb struct {
		fam      int
		key, val []byte
	}
	members := map[string][]memb{}
	for _, p := range []string{"act:lvl:", "act:src:", "act:typ:"} {
		f := famOf(p)
		for _, r := range fx.rows[f] {
			parts := strings.Split(string(r.key), ":")
			if len(parts) < 6 {
				return fmt.Errorf("%s: unexpected key shape %q", p, r.key)
			}
			ek := strings.Join(parts[len(parts)-3:], ":")
			members[ek] = append(members[ek], memb{f, r.key, r.val})
		}
	}
	f := famOf("act:op:")
	for _, r := range fx.rows[f] {
		members[string(r.val)] = append(members[string(r.val)], memb{f, r.key, r.val})
	}
	first := true
	for _, pfx := range []string{"act:change:", "act:debug:", "act:info:"} {
		pf := famOf(pfx)
		rows := append([]fxRow(nil), fx.rows[pf]...)
		sort.Slice(rows, func(i, j int) bool { return bytes.Compare(rows[i].key, rows[j].key) < 0 })
		for _, r := range rows {
			parts := strings.Split(string(r.key), ":")
			if len(parts) != 4 {
				return fmt.Errorf("%s: unexpected key shape %q", pfx, r.key)
			}
			tier, t20, ulid := parts[1], parts[2], parts[3]
			ns, err := strconv.ParseInt(t20, 10, 64)
			if err != nil {
				return fmt.Errorf("%s: %q: %w", pfx, r.key, err)
			}
			m := idRE.FindSubmatch(r.val)
			if m == nil {
				return fmt.Errorf("%s: %q holds no numeric id", pfx, r.key)
			}
			id, err := strconv.ParseInt(string(m[1]), 10, 64)
			if err != nil {
				return fmt.Errorf("%s: %q: entry id: %w", pfx, r.key, err)
			}
			s.maxEntry = max(s.maxEntry, id)
			if first || ns < s.window.lo {
				s.window.lo = ns
			}
			if first || ns > s.window.hi {
				s.window.hi = ns
			}
			first = false

			u := &unit{tier: tier}
			u.slots = []slot{
				{lit: ulid, kind: kRole, role: rEntry},
				{lit: string(m[1]), kind: kNum},
			}
			raws := []urowRaw{{fam: pf, key: r.key, val: r.val}}
			for _, mb := range members[tier+":"+t20+":"+ulid] {
				raws = append(raws, urowRaw{fam: mb.fam, key: mb.key, val: mb.val})
				if mb.fam == f {
					u.hasOp = true
					op := strings.Split(string(mb.key), ":")[2]
					u.slots = append(u.slots, slot{lit: op, kind: kRole, role: rOp})
					if ou := s.allOps[op]; ou != nil {
						u.opDef = ou.def
					}
				}
			}
			if k := tornKey(raws); k != "" {
				s.skipped = append(s.skipped, k)
				continue
			}
			u.finish(raws, nil)
			s.entries = append(s.entries, u)
		}
	}
	return nil
}

func (s *seedUnits) buildOps(fx *fixture) error {
	opF := famOf("opv2:op:")
	byID := map[string]*struct {
		rows  []urowRaw
		evts  []urowRaw
		state string
		done  bool
	}{}
	get := func(id string) *struct {
		rows  []urowRaw
		evts  []urowRaw
		state string
		done  bool
	} {
		g := byID[id]
		if g == nil {
			g = &struct {
				rows  []urowRaw
				evts  []urowRaw
				state string
				done  bool
			}{}
			byID[id] = g
		}
		return g
	}
	add := func(prefix string, idOf func(parts []string) string) {
		f := famOf(prefix)
		for _, r := range fx.rows[f] {
			id := idOf(strings.Split(string(r.key), ":"))
			if id == "" {
				continue
			}
			g := get(id)
			g.rows = append(g.rows, urowRaw{fam: f, key: r.key, val: r.val})
			switch prefix {
			case "opv3:ix:state:":
				g.state = strings.Split(string(r.key), ":")[3]
			case "opv2:done:":
				g.done = true
			}
		}
	}
	last := func(parts []string) string { return parts[len(parts)-1] }
	add("opv2:op:", func(p []string) string { return p[2] })
	add("opv3:run:", func(p []string) string { return p[2] })
	add("opv3:prog:", last)
	add("opv3:ix:def:", last)
	add("opv3:ix:state:", last)
	add("opv2:done:", last)
	add("opv3:ix:done:", last)
	evF := famOf("opv3:evt:")
	evRows := append([]fxRow(nil), fx.rows[evF]...)
	sort.Slice(evRows, func(i, j int) bool { return bytes.Compare(evRows[i].key, evRows[j].key) < 0 })
	for _, r := range evRows {
		p := strings.Split(string(r.key), ":")
		g := get(p[2])
		g.evts = append(g.evts, urowRaw{fam: evF, key: r.key, val: r.val})
	}

	ids := make([]string, 0, len(fx.rows[opF]))
	for _, r := range fx.rows[opF] {
		ids = append(ids, strings.Split(string(r.key), ":")[2])
	}
	sort.Strings(ids)
	first := true
	for _, id := range ids {
		g := byID[id]
		var opVal, runVal []byte
		for _, r := range g.rows {
			switch r.fam {
			case opF:
				opVal = r.val
			case famOf("opv3:run:"):
				runVal = r.val
			}
		}
		if tornJSON(opVal) {
			// Nothing of a torn operation row can be read, its definition least of
			// all: no entry can name it and no clone can copy it.
			s.skipped = append(s.skipped, "opv2:op:"+id)
			continue
		}
		var head struct{ DefID, Plugin string }
		if err := json.Unmarshal(opVal, &head); err != nil {
			return fmt.Errorf("opv2:op:%s: %w", id, err)
		}
		u := &unit{id: id, def: head.DefID, plugin: head.Plugin, state: g.state}
		u.slots = []slot{{lit: id, kind: kRole, role: rOp}}
		if m := traceRE.FindSubmatch(runVal); m != nil {
			u.slots = append(u.slots, slot{lit: string(m[1]), kind: kRole, role: rTrace})
		}
		if m := spanRE.FindSubmatch(runVal); m != nil {
			u.slots = append(u.slots, slot{lit: string(m[1]), kind: kRole, role: rSpan})
		}
		u.finish(g.rows, g.evts)
		s.allOps[id] = u
		if first || u.base < s.opWindow.lo {
			s.opWindow.lo = u.base
		}
		if first || u.base > s.opWindow.hi {
			s.opWindow.hi = u.base
		}
		first = false
		if !g.done || !terminalStates[g.state] {
			continue
		}
		if k := tornKey(g.rows, g.evts); k != "" {
			s.skipped = append(s.skipped, k)
			continue
		}
		s.ops = append(s.ops, u)
	}
	if len(s.ops) == 0 {
		return fmt.Errorf("the fixture holds no finished operation (succeeded, failed, canceled or dropped with a done row) to clone")
	}
	// States and checkpoints: one unit each, owned by an operation id; a torn
	// row is no template either.
	one := func(prefix string) []*unit {
		var out []*unit
		f := famOf(prefix)
		rows := append([]fxRow(nil), fx.rows[f]...)
		sort.Slice(rows, func(i, j int) bool { return bytes.Compare(rows[i].key, rows[j].key) < 0 })
		for _, r := range rows {
			if tornJSON(r.val) {
				s.skipped = append(s.skipped, string(r.key))
				continue
			}
			id := strings.Split(string(r.key), ":")[2]
			u := &unit{id: id}
			u.slots = []slot{{lit: id, kind: kRole, role: rOp}}
			u.finish([]urowRaw{{fam: f, key: r.key, val: r.val}}, nil)
			out = append(out, u)
		}
		return out
	}
	s.states = one("opv2:state:")
	s.ckpts = one("opv3:ckpt:")
	for prefix, pool := range map[string][]*unit{"opv2:state:": s.states, "opv3:ckpt:": s.ckpts} {
		if len(pool) == 0 && len(fx.rows[famOf(prefix)]) > 0 {
			return fmt.Errorf("every %s row in the fixture is torn: no template is left to clone", prefix)
		}
	}
	return nil
}

// tornKey is the key of the first torn row (tornJSON) among an operation's
// rows and events, or "" when every one parses.
func tornKey(groups ...[]urowRaw) string {
	for _, rows := range groups {
		for _, r := range rows {
			if tornJSON(r.val) {
				return string(r.key)
			}
		}
	}
	return ""
}

func (s *seedUnits) buildOpChildren(fx *fixture) error {
	// logs and errors: value templates whose clock is the row's own; the key is
	// built by the caller from the owning operation, a clock and a sequence.
	child := func(prefix string, withDef bool) ([]*unit, error) {
		var out []*unit
		f := famOf(prefix)
		rows := append([]fxRow(nil), fx.rows[f]...)
		sort.Slice(rows, func(i, j int) bool { return bytes.Compare(rows[i].key, rows[j].key) < 0 })
		for _, r := range rows {
			if tornJSON(r.val) {
				s.skipped = append(s.skipped, string(r.key))
				continue
			}
			p := strings.Split(string(r.key), ":")
			if len(p) < 4 {
				return nil, fmt.Errorf("%s: unexpected key shape %q", prefix, r.key)
			}
			ns, err := strconv.ParseInt(p[3], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%s: %q: %w", prefix, r.key, err)
			}
			u := &unit{base: ns}
			u.slots = []slot{{lit: p[2], kind: kRole, role: rOp}}
			if withDef {
				var head struct{ DefID, Plugin string }
				if err := json.Unmarshal(r.val, &head); err != nil {
					return nil, fmt.Errorf("%s: %q: %w", prefix, r.key, err)
				}
				if head.DefID != "" {
					u.slots = append(u.slots, slot{lit: strconv.Quote(head.DefID), kind: kRole, role: rDef})
				}
				if head.Plugin != "" {
					u.slots = append(u.slots, slot{lit: strconv.Quote(head.Plugin), kind: kRole, role: rPlugin})
				}
			}
			_, rfc := clockTokens(r.val)
			u.slots = append(u.slots, rfc...)
			u.rows = []urow{{fam: f, val: compile(r.val, u.slots, padOf(f))}}
			out = append(out, u)
		}
		if len(out) == 0 && len(rows) > 0 {
			return nil, fmt.Errorf("every %s row in the fixture is torn: no template is left to clone", prefix)
		}
		return out, nil
	}
	var err error
	if s.logs, err = child("opv2:log:", false); err != nil {
		return err
	}
	if s.errs, err = child("opv2:err:", true); err != nil {
		return err
	}
	// plan rows: a row with its rowix, paired by operation and name.
	rf, xf := famOf("opv2:row:"), famOf("opv2:rowix:")
	ix := map[string][]byte{}
	for _, r := range fx.rows[xf] {
		ix[string(r.key[len("opv2:rowix:"):])] = r.val
	}
	rows := append([]fxRow(nil), fx.rows[rf]...)
	sort.Slice(rows, func(i, j int) bool { return bytes.Compare(rows[i].key, rows[j].key) < 0 })
	for _, r := range rows {
		rest := string(r.key[len("opv2:row:"):])
		x, ok := ix[rest]
		if !ok {
			return fmt.Errorf("opv2:row:%s has no opv2:rowix: row", rest)
		}
		if tornJSON(r.val) || tornJSON(x) {
			s.skipped = append(s.skipped, string(r.key))
			continue
		}
		i := strings.Index(rest, ":")
		name := rest[i+1:]
		dir := name[:strings.LastIndex(name, "/")+1]
		base := name[len(dir):]
		var rp rowPair
		rp.dir, rp.rowix = dir, x
		rp.row.slots = []slot{{lit: base, kind: kRole, role: rName}}
		rp.row.rows = []urow{{fam: rf, val: compile(r.val, rp.row.slots, padOf(rf))}}
		s.rowPairs = append(s.rowPairs, rp)
	}
	if len(s.rowPairs) == 0 && len(rows) > 0 {
		return fmt.Errorf("every opv2:row: pair in the fixture is torn: no template is left to clone")
	}
	return nil
}
