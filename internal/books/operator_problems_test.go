// file: internal/books/operator_problems_test.go
// version: 0.1.0
// guid: 5d1f8b36-2c94-4e7a-9a03-7e6b4c8d1f52
// last-edited: 2026-11-28

package books

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/appconfig"
	"github.com/falkcorp/audiobook-organizer/internal/books/cutover"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	coreconfig "github.com/falkcorp/mediacore/config"
)

// problemHeads is the set of settings config.Config's problemsNormalized reads,
// derived from its source (not listed by hand) so a check added to it with no row
// in operatorSettable fails the completeness cell. A selector chain rooted at the
// receiver is followed through Config's json tags for as long as it names fields:
// c.Embedding.VectorBackend is embedding.vector_backend, c.Dedup.Signals.ScoreConfig()
// is dedup.signals (a method ends the chain), c.ITunes.ValidateLibraries(...) is itunes.
func problemHeads(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "../config/config.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if f, ok := d.(*ast.FuncDecl); ok && f.Name.Name == "problemsNormalized" {
			fn = f
		}
	}
	if fn == nil {
		t.Fatal("config.problemsNormalized not found: the settings list this cell derives has moved")
	}
	recv := fn.Recv.List[0].Names[0].Name
	seen := map[string]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		var chain []string
		var cur ast.Expr = sel
		for {
			s, ok := cur.(*ast.SelectorExpr)
			if !ok {
				break
			}
			chain = append([]string{s.Sel.Name}, chain...)
			cur = s.X
		}
		if id, ok := cur.(*ast.Ident); !ok || id.Name != recv {
			return true
		}
		var head []string
		typ := reflect.TypeFor[config.Config]()
		for _, name := range chain {
			f, ok := typ.FieldByName(name)
			if !ok {
				break
			}
			tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			head = append(head, tag)
			typ = f.Type
		}
		if len(head) > 0 {
			seen[strings.Join(head, ".")] = true
		}
		return false // the maximal chain is taken; its prefixes are not settings of their own
	})
	return slices.Sorted(func(yield func(string) bool) {
		for h := range seen {
			if !yield(h) {
				return
			}
		}
	})
}

// operatorSettable is, for every setting config.Problems reads, whether an
// operator layer can set it and what happens when one does (F7-09 D6 r6 m2). The
// evidence is the cell that runs each row through the real load path
// (ProjectOperatorSettingsLocked) under its canonical environment name.
//
//	settable     the layer's value is accepted by the load and the projection, and
//	             Problems then reports it: config check passed what start refused
//	             until it judged these (OperatorProblems).
//	coreRefuses  core's own load refuses the value (a schema enum, a duration), so
//	             config check already failed on it before the projection.
//	notSettable  no operator name reaches the field (a dropped row): the base
//	             value is the only one there is.
//	unrepresentable  the layer's value cannot be held in HEAD's field: Config keeps
//	             the base, so there is no problem to report (a negative MiB count).
//	parameter    an input to another setting's check, not checked by itself.
type settability string

const (
	settable    settability = "settable"
	coreRefuses settability = "coreRefuses"
	notSettable settability = "notSettable"
	parameter   settability = "parameter"
	// unrepresentable: the layer accepts the value but the projection cannot hold
	// it in HEAD's field (the rename table's reverse converter refuses a negative
	// MiB count), so Config keeps the base value and Problems has nothing to say.
	unrepresentable settability = "unrepresentable"
)

type problemRow struct {
	how settability
	// set is the operator values, by canonical path, that make the problem.
	set map[string]string
	// problem is the setting the message leads with, when it is not the row's name.
	problem string
}

var operatorSettable = map[string]problemRow{
	"database_type":            {how: notSettable},
	"activity_backend":         {how: settable, set: map[string]string{"modules.books.activity.backend": "sqlite"}},
	"embedding.vector_backend": {how: settable, set: map[string]string{"modules.books.embedding.vector_backend": "bogus"}},
	"backup_compression":       {how: coreRefuses, set: map[string]string{"core.backup.compression": "bogus"}},
	"backup_compression_level": {how: settable, set: map[string]string{"core.backup.compression": "gzip", "core.backup.compression_level": "99"}},
	"database_path":            {how: settable, set: map[string]string{"core.storage.path": "/nonexistent-gotham/db.pebble"}},
	"playlist_dir":             {how: settable, set: map[string]string{"modules.books.playlist.dir": "/nonexistent-gotham/playlists"}},
	"concurrent_scans":         {how: settable, set: map[string]string{"modules.books.scan.concurrent_scans": "-1"}},
	"scan_standdown_grace_seconds": {how: settable,
		set: map[string]string{"modules.books.scan.standdown_grace_seconds": "601"}},
	"auto_scan_debounce_seconds": {how: settable, set: map[string]string{"modules.books.scan.auto_scan_debounce_seconds": "-1"}},
	"operation_timeout_minutes":  {how: settable, set: map[string]string{"modules.books.operations.stale_threshold_minutes": "-1"}},
	"db_census_exact_read_mb_per_sec": {how: settable,
		set: map[string]string{"modules.books.db_census.exact_read_mb_per_sec": "-1"}},
	"db_census_exact_cooldown_hours": {how: settable,
		set: map[string]string{"modules.books.db_census.exact_cooldown_hours": "-1"}},
	"api_rate_limit_per_minute": {how: settable, set: map[string]string{"core.http.rate_limit.per_minute": "-1"}},
	// MiB -> bytes: two MiB below zero, because one MiB below rounds to zero MiB.
	"json_body_limit_mb":    {how: unrepresentable, set: map[string]string{"core.http.body.json_max_bytes": "-2097152"}},
	"upload_body_limit_mb":  {how: unrepresentable, set: map[string]string{"core.http.body.upload_max_bytes": "-2097152"}},
	"master_list_retention": {how: settable, set: map[string]string{"modules.books.master_list.retention": "-1"}},
	"enable_disk_quota":     {how: parameter},
	"disk_quota_percent": {how: settable, set: map[string]string{
		"modules.books.quota.enable_disk_quota": "true", "modules.books.quota.disk_quota_percent": "101"}},
	"activity_log_full_detail_days": {how: settable, set: map[string]string{"modules.books.activity.log_full_detail_days": "-1"}},
	"ai_journal_retention_days":     {how: coreRefuses, set: map[string]string{"core.ai.journal_retention": "-1"}},
	"organization_strategy":         {how: settable, set: map[string]string{"modules.books.organize.organization_strategy": "bogus"}},
	"folder_naming_pattern":         {how: settable, set: map[string]string{"modules.books.organize.folder_naming_pattern": "{bogus"}},
	"file_naming_pattern":           {how: settable, set: map[string]string{"modules.books.organize.file_naming_pattern": "{bogus"}},
	"supported_extensions":          {how: settable, set: map[string]string{"modules.books.scan.supported_extensions": `["mp3"]`}},
	"dedup.signals": {how: settable, problem: "dedup.signals", set: map[string]string{
		"modules.books.dedup.signals.band_certain_min": "1"}},
	"itunes": {how: settable, problem: "itunes.libraries.original.itl_path", set: map[string]string{
		"modules.books.itunes.libraries.original.itl_path": "/srv/gotham/itunes/original.itl"}},
	"protected_paths": {how: parameter},
}

func (r problemRow) lead(head string) string {
	if r.problem != "" {
		return r.problem
	}
	return head
}

// TestOperatorProblems_EverySettingIsClassified: every setting problemsNormalized
// reads has a row of operatorSettable, and every row is one it reads, so a check
// added there cannot be left out of the table (and so out of config check). The
// list of settings is derived from the source.
func TestOperatorProblems_EverySettingIsClassified(t *testing.T) {
	heads := problemHeads(t)
	if len(heads) < 20 {
		t.Fatalf("derived only %d settings from problemsNormalized: %v", len(heads), heads)
	}
	for _, h := range heads {
		if _, ok := operatorSettable[h]; !ok {
			t.Errorf("config.Problems reads %s, which has no row in operatorSettable: say whether an operator layer can set it", h)
		}
	}
	for h := range operatorSettable {
		if !slices.Contains(heads, h) {
			t.Errorf("operatorSettable names %s, which problemsNormalized does not read", h)
		}
	}
}

// TestOperatorProblems_OperatorSettableSettings is the evidence behind the table:
// each setting an operator layer can set is set through its canonical environment
// name, loaded as the boot loads the operator layers, and judged. A settable one
// loads, is locked by the layer, and OperatorProblems reports it by its own name;
// a core-refused one fails the load; a not-settable one has no row target at all;
// a parameter alone makes no problem. concurrent_scans is the positive control: a
// harness that could reach nothing would make every other row read "none".
func TestOperatorProblems_OperatorSettableSettings(t *testing.T) {
	for head, row := range operatorSettable {
		t.Run(head, func(t *testing.T) {
			operatorEnv(t)
			switch row.how {
			case notSettable:
				r, ok := cutover.Table().Row(head)
				if !ok || len(r.Targets) != 0 {
					t.Fatalf("%s is marked not settable but the rename table gives it targets: %+v", head, r)
				}
				return
			case parameter:
				r, ok := cutover.Table().Row(head)
				if !ok || len(r.Targets) == 0 {
					t.Fatalf("%s has no row target to set", head)
				}
				t.Setenv(cutover.CanonicalEnv(coreconfig.Path(r.Targets[0].Path)), "true")
				if r.Targets[0].Kind == cutover.TargetKey && strings.HasSuffix(r.Targets[0].Path, "protected_paths") {
					t.Setenv(cutover.CanonicalEnv(coreconfig.Path(r.Targets[0].Path)), `["/srv/gotham"]`)
				}
				cfg, locks, err := ProjectOperatorSettingsLocked(t.Context(), Module(), BootInputs{})
				if err != nil {
					t.Fatal(err)
				}
				if got := OperatorProblems(cfg, locks); len(got) != 0 {
					t.Errorf("a parameter alone made problems: %q", got)
				}
				return
			}
			for p, v := range row.set {
				t.Setenv(cutover.CanonicalEnv(coreconfig.Path(p)), v)
			}
			cfg, locks, err := ProjectOperatorSettingsLocked(t.Context(), Module(), BootInputs{})
			if row.how == unrepresentable {
				if err != nil {
					t.Fatalf("the load refused %v: %v", row.set, err)
				}
				if got := cfg.Problems(); len(got) != 0 {
					t.Errorf("the projection held a value it cannot represent: %q", got)
				}
				return
			}
			if row.how == coreRefuses {
				if err == nil {
					t.Fatalf("core accepted %v", row.set)
				}
				return
			}
			if err != nil {
				t.Fatalf("the load refused %v: %v", row.set, err)
			}
			lead := row.lead(head)
			var found []string
			for _, m := range OperatorProblems(cfg, locks) {
				if headsRelated(appconfig.ProblemHead(m), lead) {
					found = append(found, m)
				}
			}
			if len(found) == 0 {
				t.Fatalf("%v set by an operator layer: OperatorProblems = %q, want one that leads with %s\nlocks = %v\nProblems = %q",
					row.set, OperatorProblems(cfg, locks), lead, locks, cfg.Problems())
			}
			if len(locks) == 0 {
				t.Errorf("no setting is locked by the layer that set %v", row.set)
			}
		})
	}
}

// TestOperatorProblems_EveryMessageLeadsWithItsSetting: an all-bad Config's
// problems each lead with a setting's HEAD name (or one that is an ancestor or
// descendant of one), and together name every setting problemsNormalized reads.
// The leading word is how config check decides a problem is on a setting an
// operator layer sets, so a message that leads with anything else (it said
// "supported extension" and "unknown backup compression" until r6) is a problem
// config check cannot place. Mutant: lead the supported-extensions message with
// "supported extension" again and this fails naming it.
func TestOperatorProblems_EveryMessageLeadsWithItsSetting(t *testing.T) {
	bad := config.Config{
		DatabaseType: "x", ActivityBackend: "sqlite", DatabasePath: "/nonexistent-gotham/db", PlaylistDir: "/nonexistent-gotham/pl",
		ConcurrentScans: -1, ScanStandDownGraceSeconds: 601, AutoScanDebounceSeconds: -1, OperationTimeoutMinutes: -1,
		DBCensusExactReadMBPerSec: -1, DBCensusExactCooldownHours: -1, APIRateLimitPerMinute: -1, JSONBodyLimitMB: -1,
		UploadBodyLimitMB: -1, MasterListRetention: -1, EnableDiskQuota: true, DiskQuotaPercent: 101,
		ActivityLogFullDetailDays: -1, AIJournalRetentionDays: -1, OrganizationStrategy: "bogus",
		FolderNamingPattern: "{bogus", FileNamingPattern: "{bogus", SupportedExtensions: []string{"mp3"},
	}
	bad.Embedding.VectorBackend = "bogus"
	bad.BackupCompression = "bogus"
	bad.Dedup.Signals.BandCertainMin = 1
	bad.ITunes.Libraries.Original.ITLPath = "/srv/gotham/itunes/original.itl"
	level := bad
	level.BackupCompression, level.BackupCompressionLevel = "gzip", 99 // the codec error ends the level check
	msgs := append(bad.Problems(), level.Problems()...)

	var rows []string
	for _, r := range cutover.Table().Rows {
		rows = append(rows, r.Head)
	}
	for _, m := range msgs {
		ph := appconfig.ProblemHead(m)
		if !slices.ContainsFunc(rows, func(r string) bool { return headsRelated(ph, r) }) {
			t.Errorf("a problem leads with %q, which names no setting of the rename table: %.100s", ph, m)
		}
	}
	for _, h := range problemHeads(t) {
		if operatorSettable[h].how == parameter {
			continue // read only as another setting's input; its own problems are that setting's
		}
		lead := operatorSettable[h].lead(h)
		if !slices.ContainsFunc(msgs, func(m string) bool { return headsRelated(appconfig.ProblemHead(m), lead) }) {
			t.Errorf("the all-bad Config makes no problem that leads with %s (a setting problemsNormalized reads): extend the Config here", lead)
		}
	}
}

// TestOperatorProblems_OnlyLockedSettings: a bad value on a setting no operator
// layer sets is not refused (its value is the store's, judged at start), and the
// same value on a locked one is. Mutant: drop the locks test in OperatorProblems
// and the unlocked half fails; compare the leading word without trimming its colon
// (ProblemHead) and activity_backend, which leads "activity_backend:", is missed.
func TestOperatorProblems_OnlyLockedSettings(t *testing.T) {
	cfg := config.Config{DatabaseType: "pebble", ActivityBackend: "sqlite", ConcurrentScans: -1, SupportedExtensions: []string{"mp3"}}
	cfg.Dedup.Signals.BandCertainMin = 1
	if all := cfg.Problems(); len(all) < 4 {
		t.Fatalf("the Config makes %d problems: %q", len(all), all)
	}
	if got := OperatorProblems(cfg, map[string]string{}); len(got) != 0 {
		t.Errorf("no layer sets anything, yet %q was refused", got)
	}
	if got := OperatorProblems(cfg, map[string]string{"scan_standdown_grace_seconds": "env ABO_X"}); len(got) != 0 {
		t.Errorf("a lock on another setting refused %q", got)
	}
	for locked, want := range map[string]string{
		"concurrent_scans":               "concurrent_scans must be >= 0",
		"activity_backend":               "activity_backend: sqlite is no longer supported",
		"supported_extensions":           "supported_extensions entry",
		"dedup.signals.band_certain_min": "dedup.signals:",
	} {
		got := OperatorProblems(cfg, map[string]string{locked: "flag --set"})
		if len(got) != 1 || !strings.Contains(got[0], want) {
			t.Errorf("locked %s: OperatorProblems = %q, want exactly the one holding %q", locked, got, want)
		}
	}
}

// TestOperatorProblems_NeverFormatsASecretValue (F7-09 D6 r6 m2, consistent with
// r5 MAJOR-1): config check prints config.Problems' messages for the settings an
// operator layer sets. A marker is put in every secret field of an all-bad Config
// (every top-level field the rename table maps to a secret) and no message may
// carry it. Mutant: add a secret field's value to any message of problemsNormalized.
func TestOperatorProblems_NeverFormatsASecretValue(t *testing.T) {
	const marker = "Zsasz-0f3a"
	cfg := config.Config{
		DatabaseType: "x", ActivityBackend: "sqlite", DatabasePath: "/nonexistent-gotham/db", ConcurrentScans: -1,
		OrganizationStrategy: "bogus", FolderNamingPattern: "{bogus", FileNamingPattern: "{bogus",
		SupportedExtensions: []string{"mp3"}, EnableDiskQuota: true, DiskQuotaPercent: 101, BackupCompression: "bogus",
	}
	cfg.Dedup.Signals.BandCertainMin = 1
	var set []string
	v := reflect.ValueOf(&cfg).Elem()
	for _, r := range cutover.Table().Rows {
		if !r.Top {
			continue
		}
		secret := slices.ContainsFunc(r.Targets, func(tg cutover.Target) bool { return tg.Kind == cutover.TargetSecret })
		if !secret {
			continue
		}
		for i := range v.NumField() {
			// A secret field is json:"-" (it never serializes), so its row head is
			// the mapstructure name.
			sf := v.Type().Field(i)
			tag, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
			if tag == "-" {
				tag, _, _ = strings.Cut(sf.Tag.Get("mapstructure"), ",")
			}
			if tag == r.Head && v.Field(i).Kind() == reflect.String && v.Field(i).CanSet() {
				v.Field(i).SetString(marker)
				set = append(set, r.Head)
			}
		}
	}
	if len(set) < 5 || !slices.Contains(set, "smtp_password") {
		t.Fatalf("set the marker in %v only: the cell does not reach the secret fields", set)
	}
	msgs := cfg.Problems()
	if len(msgs) < 6 {
		t.Fatalf("only %d problems: %q", len(msgs), msgs)
	}
	for _, m := range msgs {
		if strings.Contains(m, marker) {
			t.Errorf("a problem carries a secret field's value: %s", m)
		}
	}
}

// TestOperatorProblems_DoesNotProbeAPathNoLayerSets: config.Problems stats the
// parent of database_path and playlist_dir and creates and removes a probe file in
// database_path's, so judging the default store location would write into the
// state directory from a command that promises to open and create nothing. An
// unlocked path is not read; a locked one is judged as the start judges it. The
// directory's modification time is the witness: a probe file's creation and
// removal both move it. Mutant: drop the blanking of unlocked paths.
func TestOperatorProblems_DoesNotProbeAPathNoLayerSets(t *testing.T) {
	long := time.Date(2001, 1, 2, 3, 4, 5, 0, time.UTC)
	dir := t.TempDir()
	if err := os.Chtimes(dir, long, long); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{DatabasePath: dir + "/audiobooks.pebble", PlaylistDir: dir + "/missing/playlists"}
	if got := OperatorProblems(cfg, map[string]string{}); len(got) != 0 {
		t.Fatalf("no layer sets a path, yet %q", got)
	}
	st, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(long) {
		t.Errorf("judging an unset path changed the directory (modified %v): a probe file was created", st.ModTime())
	}
	got := OperatorProblems(cfg, map[string]string{"playlist_dir": "env ABO_X"})
	if len(got) != 1 || !strings.Contains(got[0], "playlist_dir parent directory") {
		t.Errorf("a locked playlist_dir is judged, got %q", got)
	}
}
