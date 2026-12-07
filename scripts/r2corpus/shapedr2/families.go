// file: scripts/r2corpus/shapedr2/families.go
// version: 0.2.0
// guid: c41f8a62-7d09-4b35-9e2c-5a6b0d3f18e7
// last-edited: 2026-12-07

//go:build r2corpus_shaped_r2

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// disposition is what the generator does with one P1 family.
type disposition string

const (
	// dispGrow: the family is grown to its P1 count by cloning whole entity
	// groups from the fixture's rows (an activity entry with its index rows, an
	// operation with its index rows and children, an API key with its indexes).
	dispGrow disposition = "grow"
	// dispKept: the fixture's rows stay as they are, however the fixture count
	// compares to P1: the family is registry-owned, derived from owners outside
	// the P1 families, or already at or above its P1 count.
	dispKept disposition = "kept"
	// dispAbsent: the fixture holds no row of the family, so there is nothing to
	// clone and the generator invents none. The set is pinned below; a family
	// outside it with no row is an error.
	dispAbsent disposition = "absent"
	// dispCore: the family's rows moved into a core keyspace at R2 (identity into
	// c/auth/ and c/rbac/, operations into c/tasks/), so the fixture holds none
	// under the old prefix and the row writer writes none. The reason names where
	// core holds them. The API-key family is grown there by the identity stage
	// through core's own service; the operation families are grown as core runs
	// by this program's tasks stage (tasks.go) through core's own importer.
	dispCore disposition = "core"
)

type famDef struct {
	prefix string
	disp   disposition
	// reason is the one-line why for kept and absent families, and for a grown
	// family whose count cannot reach P1 without breaking consistency.
	reason string
}

// The mapping of every P1 family (internal/books/testdata/r2corpus/p1_counts.json)
// to what this generator does with it. The R2 cutover renamed none of the
// activity and setting families, so those map to themselves: the books claims
// record (c/storage/claims) still lists their prefixes read-write. The identity
// and operation families are the exception. books.identity-cutover moved the
// identity rows (apikey:, u:, role:, invite:, oauthid:) into core's c/auth/ and
// c/rbac/, and books.tasks-cutover (M4) imported every operation (opv2:*,
// opv3:*) into core's c/tasks/ as a run with its pages, checkpoints and rows, so
// the fixture holds none under the old prefixes. The row writer never writes a
// raw row under c/, so they are dispCore here; the tasks stage grows c/tasks/ to
// the operation families' P1 counts (taskTargets in tasks.go maps them). The step that drained config, config-cutover,
// moved four retired named keys of setting: (openai_api_key, google_books_api_key,
// hardcover_api_token, basic_auth_password) into c/config and c/secrets; the
// setting: family keeps its other keys.
var famTable = []famDef{
	{"act:change:", dispGrow, ""},
	{"act:debug:", dispGrow, ""},
	{"act:digest:", dispAbsent, "written only by the activity compaction (compactSet in pebble_activity_store.go, run by the nightly compact-activity-log op); no entry in the fixture's generation run was old enough to roll up, so no R2 writer ever wrote one"},
	{"act:info:", dispKept, "the fixture already holds P1's count (a scaled run keeps them, never deletes)"},
	{"act:lvl:", dispGrow, "one row per activity entry; P1 holds 155 more than its entry families do (154 digest entries, which have no template, and one), so the index follows the entries it can clone"},
	{"act:op:", dispGrow, "one row per activity entry that carries an operation"},
	{"act:src:", dispGrow, "one row per activity entry; see act:lvl:"},
	{"act:typ:", dispGrow, "one row per activity entry; see act:lvl:"},
	{"apikey:", dispCore, "moved to core as c/auth/apikey (record, token-hash index, per-user index): the fixture holds fewer than P1's 584; the identity stage mints the rest through auth.Service.AdminCreateAPIKey"},
	{"idx:", dispKept, "indexes of owners outside the P1 families (abs_sess, ubs, upl and similar): nothing here to clone them from"},
	{"invite:", dispCore, "moved to core as c/auth/inviteallow: the fixture holds P1's count; nothing to add"},
	{"oauthid:", dispCore, "moved to core as c/auth/identity (record and per-user index): the fixture holds P1's count; nothing to add"},
	{"opv2:act:", dispCore, "moved to core by M4 (books.tasks-cutover) with the run it belongs to (indexes, events, checkpoints): the tasks stage's clones carry their templates' share"},
	{"opv2:def:", dispCore, "moved to core as c/tasks/def, the definition snapshot the build rewrites from its own catalogue at boot: nothing to grow"},
	{"opv2:done:", dispCore, "moved to core by M4 (books.tasks-cutover) with the run it belongs to (indexes, events, checkpoints): the tasks stage's clones carry their templates' share"},
	{"opv2:err:", dispCore, "moved to core as c/tasks/page log lines (level error) by M4: grown with opv2:log: by the tasks stage"},
	{"opv2:log:", dispCore, "moved to core as c/tasks/page log lines by M4 (merged with the error lines): the tasks stage grows them to P1's log and error counts together"},
	{"opv2:op:", dispCore, "moved to core as c/tasks/run (one run per operation, with its queue and kind, state and done indexes) by M4 (books.tasks-cutover): the tasks stage (tasks.go) grows core's runs to P1's count through core's importer"},
	{"opv2:open:", dispCore, "moved to core by M4 (books.tasks-cutover) with the run it belongs to (indexes, events, checkpoints): the tasks stage's clones carry their templates' share"},
	{"opv2:row:", dispCore, "moved to core as c/tasks/row by M4: the tasks stage grows them to P1's count"},
	{"opv2:rowix:", dispCore, "folded into c/tasks/row by M4 (core keeps no separate row index)"},
	{"opv2:state:", dispCore, "moved to core by M4 (books.tasks-cutover) with the run it belongs to (indexes, events, checkpoints): the tasks stage's clones carry their templates' share"},
	{"opv2:strike:", dispCore, "written only by the registry's watchdog, never by M4: core keeps its own strikes, and none fired in the fixture's generation run"},
	{"opv3:ckpt:", dispCore, "moved to core by M4 (books.tasks-cutover) with the run it belongs to (indexes, events, checkpoints): the tasks stage's clones carry their templates' share"},
	{"opv3:evt:", dispCore, "moved to core by M4 (books.tasks-cutover) with the run it belongs to (indexes, events, checkpoints): the tasks stage's clones carry their templates' share"},
	{"opv3:ix:def:", dispCore, "moved to core by M4 (books.tasks-cutover) with the run it belongs to (indexes, events, checkpoints): the tasks stage's clones carry their templates' share"},
	{"opv3:ix:done:", dispCore, "moved to core by M4 (books.tasks-cutover) with the run it belongs to (indexes, events, checkpoints): the tasks stage's clones carry their templates' share"},
	{"opv3:ix:state:", dispCore, "moved to core by M4 (books.tasks-cutover) with the run it belongs to (indexes, events, checkpoints): the tasks stage's clones carry their templates' share"},
	{"opv3:meta:", dispCore, "a HEAD aggregate M4 does not carry: core derives run counts from its state index"},
	{"opv3:prog:", dispCore, "moved to core by M4 (books.tasks-cutover) with the run it belongs to (indexes, events, checkpoints): the tasks stage's clones carry their templates' share"},
	{"opv3:run:", dispCore, "moved to core by M4 (books.tasks-cutover) with the run it belongs to (indexes, events, checkpoints): the tasks stage's clones carry their templates' share"},
	{"role:", dispCore, "moved to core as c/rbac/role: the fixture holds P1's count and more; nothing to add"},
	{"setting:", dispKept, "named configuration keys, not entities (and the R2 config cutover drained four of them into core): a clone would be a key nothing reads; the fixture's rows stay"},
	{"setting:repairs_last_apply_op:", dispAbsent, "written only by the repairs apply handler (internal/server/handlers/repairs/handler.go); no repair ran in the fixture's generation run, so no R2 writer ever wrote one"},
	{"setting:repairs_last_completed_plan_op:", dispAbsent, "written only by the repairs.plan op (recordCompletedPlan in internal/plugins/maintenance/repairs_ops.go); no repair ran in the fixture's generation run, so no R2 writer ever wrote one"},
	{"setting:repairs_last_plan_op:", dispAbsent, "written only by the repairs plan handler and the repairs.apply op's replan (internal/plugins/maintenance/repairs_ops.go); no repair ran in the fixture's generation run, so no R2 writer ever wrote one"},
	{"u:", dispCore, "moved to core as c/auth/user: the fixture holds at least P1's count; nothing to add"},
}

// padFields names, per family, the one top-level string field of free text a
// clone may grow or shrink to reach the family's byte share: a summary no step
// reads. (The tasks stage pads a log line's message the same way: padLog.) Every other field of every other family is cloned as the
// template had it, whatever the byte share: the report says how far each family
// lands from P1 instead of forcing a typed value (a hash, an ID, a timestamp, an
// enum, a base64 blob) to the size.
var padFields = map[string]string{
	"act:change:": "summary",
	"act:debug:":  "summary",
}

// padOf is the pad field of family index f (-1: none).
func padOf(f int) string {
	if f < 0 {
		return ""
	}
	return padFields[famTable[f].prefix]
}

// p1Family is one row of p1_counts.json: a key prefix and the owner's measured
// keys, raw key bytes and raw value bytes under it (counts only; 09 section 9.7 P1).
type p1Family struct {
	Prefix        string `json:"prefix"`
	Keys          int64  `json:"keys"`
	RawKeyBytes   int64  `json:"raw_key_bytes"`
	RawValueBytes int64  `json:"raw_value_bytes"`
}

// famIndex maps a prefix to its famTable index.
var famIndex = func() map[string]int {
	m := make(map[string]int, len(famTable))
	for i, f := range famTable {
		m[f.prefix] = i
	}
	return m
}()

// loadCounts reads p1_counts.json and checks it against famTable: the same
// prefixes, nothing more and nothing less, so a P1 file that gains a family
// fails here instead of being left out of the shaped store silently.
func loadCounts(path string) ([]p1Family, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c struct {
		Families []p1Family `json:"families"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// One entry per famTable slot, in famTable order.
	out := make([]p1Family, len(famTable))
	seen := make([]bool, len(famTable))
	var unknown []string
	for _, f := range c.Families {
		i, ok := famIndex[f.Prefix]
		if !ok {
			unknown = append(unknown, f.Prefix)
			continue
		}
		if seen[i] {
			return nil, fmt.Errorf("%s: prefix %q listed twice", path, f.Prefix)
		}
		if f.Keys < 0 || f.RawKeyBytes < 0 || f.RawValueBytes < 0 {
			return nil, fmt.Errorf("%s: prefix %q has a negative count", path, f.Prefix)
		}
		seen[i], out[i] = true, f
	}
	var missing []string
	for i, f := range famTable {
		if !seen[i] {
			missing = append(missing, f.prefix)
		}
	}
	if len(unknown)+len(missing) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("%s does not match the generator's family table (families.go): in the file but not the table %v; in the table but not the file %v; give each new family a disposition", path, unknown, missing)
	}
	return out, nil
}

// classifier maps a key to the family the P1 census counted it under: the
// longest registered prefix (the registry's nesting rule: a parent's figures
// exclude every registered child). The table's own prefixes join the registry's.
type classifier struct {
	byFirst [256][]string // longest first
}

func newClassifier() *classifier {
	set := map[string]bool{}
	for _, f := range store.KeyFamilies() {
		set[f.Prefix] = true
	}
	for _, f := range famTable {
		set[f.prefix] = true
	}
	c := &classifier{}
	for p := range set {
		if p == "" {
			continue
		}
		c.byFirst[p[0]] = append(c.byFirst[p[0]], p)
	}
	for b := range c.byFirst {
		l := c.byFirst[b]
		sort.Slice(l, func(i, j int) bool {
			if len(l[i]) != len(l[j]) {
				return len(l[i]) > len(l[j])
			}
			return l[i] < l[j]
		})
	}
	return c
}

// of returns the famTable index of key's family, or -1 when the longest covering
// prefix is not a counted family (the key is "other": never counted, never touched).
func (c *classifier) of(key []byte) int {
	if len(key) == 0 {
		return -1
	}
	k := string(key)
	for _, p := range c.byFirst[key[0]] {
		if strings.HasPrefix(k, p) {
			if i, ok := famIndex[p]; ok {
				return i
			}
			return -1
		}
	}
	return -1
}
