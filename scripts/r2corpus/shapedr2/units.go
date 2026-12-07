// file: scripts/r2corpus/shapedr2/units.go
// version: 0.2.0
// guid: a07d3f81-5c26-4e94-83b0-2f1e6c9d7a45
// last-edited: 2026-12-07

//go:build r2corpus_shaped_r2

package main

import (
	"bytes"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

// Roles of the ids a clone owns.
const (
	rEntry = iota // an activity entry's ULID
	rOp           // a run's ULID (an operation's, before M4 imported it)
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
	base  int64 // the unit's earliest clock token, UnixNano

	// Activity entries.
	hasOp  bool       // an entry that carries an operation (a run, since M4)
	opKind tasks.Kind // such an entry's run's kind
	tier   string     // an entry's tier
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

// finish adds the clock tokens of every row (keys and values) to the unit's
// slots, sets its base, and compiles the rows.
func (u *unit) finish(raws []urowRaw) {
	var all []byte
	for _, r := range raws {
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
}

type urowRaw struct {
	fam      int
	key, val []byte
}

var idRE = regexp.MustCompile(`"id":(\d{15,})`)

// famOf resolves a prefix to its table index; a prefix the table lacks is a
// programming error caught at start.
func famOf(prefix string) int {
	i, ok := famIndex[prefix]
	if !ok {
		panic("families.go has no family " + prefix)
	}
	return i
}

// seedUnits is the row writer's templates: the fixture's activity entries. The
// operations are core runs since M4 and the tasks stage clones them (tasks.go).
type seedUnits struct {
	entries  []*unit                // activity entries, in key order
	window   struct{ lo, hi int64 } // fixture entries' clock window
	maxEntry int64                  // largest activity id in the fixture
	// skipped are the fixture keys of the rows that kept a would-be template out
	// of its pool because they are torn (tornJSON): cloning one would multiply a
	// corruption P1 does not have. One key per skipped template, sorted.
	skipped []string
}

// buildSeed builds the entry templates; kindOf is the fixture's runs by ID, so
// an entry that carries an operation knows its run's kind.
func buildSeed(fx *fixture, kindOf map[string]tasks.Kind) (*seedUnits, error) {
	s := &seedUnits{}
	if err := s.buildEntries(fx, kindOf); err != nil {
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
	for _, u := range s.entries {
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

func (s *seedUnits) buildEntries(fx *fixture, kindOf map[string]tasks.Kind) error {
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
					u.opKind = kindOf[op]
				}
			}
			if k := tornKey(raws); k != "" {
				s.skipped = append(s.skipped, k)
				continue
			}
			u.finish(raws)
			s.entries = append(s.entries, u)
		}
	}
	return nil
}

// tornKey is the key of the first torn row (tornJSON) among a unit's rows, or
// "" when every one parses.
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
