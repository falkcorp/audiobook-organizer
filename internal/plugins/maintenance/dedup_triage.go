// file: internal/plugins/maintenance/dedup_triage.go
// version: 1.9.1
// guid: 3a4b5c6d-7e8f-9012-abcd-ef1234567890
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/mediacore/tasks"
)

// dedupExactTriageKind is rule R3: the native kind of maintenance.dedup-exact-triage.
const dedupExactTriageKind tasks.Kind = "books.maintenance.dedup-exact-triage"

// TriageClass labels the inferred population of a dedup candidate.
type TriageClass string

const (
	// TriageClassGenuine — file-hash, ISBN/ASIN, or metadata-source-hash signal
	// present. These candidates represent real duplicates and must NOT be purged.
	TriageClassGenuine TriageClass = "genuine"

	// TriageClassStub — one or both books have no real audio (< 256 KiB file size
	// with sub-5-second duration). The match was noise from an empty placeholder.
	TriageClassStub TriageClass = "stub"

	// TriageClassFragment — duration ratio between the two books is < 5%, suggesting
	// one is a single iTunes chapter (fragment) matched against the full book.
	// These are CONS-FRAG artifacts that survived PurgeStaleCandidates because they
	// live in different directories. Only classified as fragment when neither book
	// shows a CONS-17 suspect duration (> maxPlausibleAudioSeconds with no
	// DurationVerifiedAt stamp) — otherwise falls through to unknown.
	TriageClassFragment TriageClass = "fragment"

	// TriageClassTitleLeak — an exact-layer candidate with no hard signal
	// (file-hash / ISBN / meta-hash) in the ScoreBreakdown, where EITHER
	//   (a) both books are iTunes imports (the original CONS-17 signature), OR
	//   (b) the two books carry an identical normalized title (the leak's own
	//       evidence, provenance-independent).
	// These are CONS-17 artifacts: the iTunes importer set every track's title
	// to the first track's title, causing spurious title-identity matches
	// across unrelated chapters. Branch (b) exists because proven title-leak
	// books live under the organized library path after being moved out of the
	// iTunes tree — the both-iTunes precondition alone classified 0 of 6,921
	// proven title-leak pairs. Books under ANY library path qualify when the
	// title-identity evidence fires.
	//
	// NOT purgeable since 2026-12-09. A 208-pair stratified sample on prod
	// found that once the stale pairs (one side merged away or trashed) are
	// taken out, 32 of 76 sampled title_leak pairs between two LIVE books
	// were real duplicates (~44%, about 258 of 584). A title leak is now a
	// review-queue label only.
	TriageClassTitleLeak TriageClass = "title_leak"

	// TriageClassStale — one or both books are retired (in the trash or merged
	// into another book; Book.IsRetired). The scanner never emits a pair with a
	// retired side, so the row is a leftover from before the merge or trash,
	// and a pair between the live merge target and the other book is the
	// scanner's to find on its own. Measured on prod 2026-12-09: 1,720 of
	// 2,304 title_leak rows had a retired side; 0 of 122 sampled pairs with
	// BOTH sides retired was a real duplicate. Purgeable (dismissed, so the
	// row stays on record and can be reopened).
	TriageClassStale TriageClass = "stale"

	// TriageClassUnknown — pre-T015 candidate with no ScoreBreakdown, or a
	// combination of signals that doesn't fit the above buckets cleanly.
	// These must be reviewed manually; they are never auto-purged.
	TriageClassUnknown TriageClass = "unknown"
)

// TriageExample records minimal context on a sampled candidate for the report.
type TriageExample struct {
	CandidateID int64  `json:"candidate_id"`
	BookAID     string `json:"book_a_id"`
	BookBID     string `json:"book_b_id"`
	BookATitle  string `json:"book_a_title"`
	BookBTitle  string `json:"book_b_title"`
	Layer       string `json:"layer"`
	Reason      string `json:"reason"`
}

// TriagePopulation holds the count and up to 5 examples for one class.
type TriagePopulation struct {
	Class    TriageClass     `json:"class"`
	Count    int             `json:"count"`
	Examples []TriageExample `json:"examples,omitempty"`
}

// TriageReport is the output of the dry-run triage op.
// It is logged as JSON at the end of the run and returned as op result data.
type TriageReport struct {
	ScannedAt      time.Time                        `json:"scanned_at"`
	TotalScanned   int                              `json:"total_scanned"`
	Populations    map[TriageClass]TriagePopulation `json:"populations"`
	PurgeableCount int                              `json:"purgeable_count"`
	KeepCount      int                              `json:"keep_count"`
	ReviewCount    int                              `json:"review_count"`
	// BookLookupErrors counts GetBookByID failures during triage. Failed
	// lookups classify with a nil book, so a nonzero value means the
	// population counts may be skewed toward stub/unknown.
	BookLookupErrors int `json:"book_lookup_errors,omitempty"`
	// DismissedCount is the number of purgeable candidates (stub/stale)
	// actually dismissed via UpdateCandidateStatus. Only populated when the op
	// ran with apply=true; stays 0 in dry-run mode, where PurgeableCount above
	// already communicates "would dismiss this many".
	DismissedCount int `json:"dismissed_count,omitempty"`
}

// purgeableClasses are the populations safe to delete without human review.
// TriageClassFragment is intentionally excluded: duration-data quality issues
// (CONS-17 books with unverified ms-stored durations) mean fragment candidates
// require manual review before any purge is authorised.
//
// TriageClassTitleLeak is excluded too (2026-12-09): see its comment.
var purgeableClasses = map[TriageClass]bool{
	TriageClassStub:  true,
	TriageClassStale: true,
}

// IsPurgeable reports whether cls is safe to delete without human review.
func IsPurgeable(cls TriageClass) bool { return purgeableClasses[cls] }

// minPlausibleAudioBytes is copied from internal/dedup/engine.go to avoid an
// import cycle. Files smaller than this with sub-5-second duration are stubs.
const minPlausibleAudioBytes = 256 * 1024

// maxPlausibleAudioSeconds is the upper bound for a sane audiobook duration.
// Any unverified book exceeding this almost certainly has its duration stored
// as milliseconds (CONS-17 iTunes-importer bug). 360 000 s = 100 hours.
const maxPlausibleAudioSeconds = 360_000

// TriageFiles carries the live book_file rows of both books of a candidate
// (GetBookFiles: retired rows already left out). nil means "not loaded": the
// file-overlap check is then skipped.
type TriageFiles struct {
	A, B []database.BookFile
}

// ClassifyCandidate classifies a dedup candidate without its file rows. See
// ClassifyCandidateWithFiles.
func ClassifyCandidate(c database.DedupCandidate, a, b *database.Book) (TriageClass, string) {
	return ClassifyCandidateWithFiles(c, a, b, nil)
}

// ClassifyCandidateWithFiles classifies a dedup candidate into one of the
// triage populations. It returns the class and a short human-readable reason
// string. a and b may be nil if the book was deleted; in that case it falls to
// unknown. files, when non-nil, lets a shared audio file mark the pair genuine.
func ClassifyCandidateWithFiles(c database.DedupCandidate, a, b *database.Book, files *TriageFiles) (TriageClass, string) {
	if a == nil || b == nil {
		return TriageClassUnknown, "one or both books missing"
	}

	// 0. Stale: a retired side means the pair is a leftover the scanner would
	// never emit again. Checked first: whatever else the pair looks like, a
	// merged-away or trashed book is nothing to merge into.
	if a.IsRetired() {
		return TriageClassStale, fmt.Sprintf("book A (%s) is retired (trashed or merged into another book)", a.ID)
	}
	if b.IsRetired() {
		return TriageClassStale, fmt.Sprintf("book B (%s) is retired (trashed or merged into another book)", b.ID)
	}

	// 1. Stub: either book has a tiny file + no real audio duration.
	if isTriageStub(a) {
		return TriageClassStub, fmt.Sprintf("book A (%s) is a byte-empty stub", a.ID)
	}
	if isTriageStub(b) {
		return TriageClassStub, fmt.Sprintf("book B (%s) is a byte-empty stub", b.ID)
	}

	// 2. Hard signal in ScoreBreakdown → genuine duplicate.
	if hasHardSignal(c) {
		return TriageClassGenuine, hardSignalName(c)
	}

	// 2b. The books' own files overlap: they share an audio file (same
	// content hash) or files of matching length that cover at least half of
	// the shorter book. Prod sample 2026-12-09: 18 of 18 such pairs were real
	// duplicates and no true leak had the overlap. Three of them shared a file
	// hash on a row whose rule was title_author or organize_collision, which
	// hasHardSignal does not read.
	if files != nil {
		if reason := fileOverlap(files.A, files.B); reason != "" {
			return TriageClassGenuine, reason
		}
	}

	// 3. Fragment-vs-full: duration ratio < 5%.
	if cls, reason, ok := checkFragment(c, a, b); ok {
		return cls, reason
	}

	// 4. Title-leak: exact-layer candidate, no hard signal (step 2 already
	// returned genuine for any hard-signal breakdown), and EITHER both books
	// are iTunes imports (original CONS-17 signature) OR the two books share
	// an identical normalized title (the leak's own evidence). The identical-
	// title branch is deliberately stricter than the engine's Levenshtein<=2
	// exact-title matcher: title-leak classification feeds a purge decision,
	// so only verified title identity qualifies a non-iTunes pair. Note the
	// "exact" layer also covers ISBN / file-hash / duration emitters — for a
	// pre-T015 nil-breakdown row that provenance is unknowable, which is why
	// the title-identity evidence is required rather than layer alone.
	//
	// A pair the books THEMSELVES say is one work never reaches the purge,
	// whatever its ScoreBreakdown recorded: the exact-title emitter writes only
	// its own title provenance, so a pair that also shares an ISBN or ASIN, or
	// whose runtimes agree, arrives here with "no hard signal". Measured on
	// production 2026-12-06: three of the five sampled "title_leak" pairs were
	// real duplicates (one sharing ISBN-13 and ASIN, two with equal runtimes).
	// A leak pairs DIFFERENT audio under one leaked title, so the title branch
	// below also needs the runtimes to disagree; when either runtime is unknown
	// the pair cannot be told apart from a duplicate and goes to review.
	if c.Layer == "exact" {
		if id := sharedIdentifier(a, b); id != "" {
			return TriageClassGenuine, "books share " + id + " (no hard signal on the row)"
		}
		leakReason := ""
		if a.ITunesPersistentID != nil && b.ITunesPersistentID != nil {
			leakReason = "both books are iTunes imports with exact-layer title match and no hard signal"
		} else if t := normalizedLeakTitle(a.Title); t != "" && t == normalizedLeakTitle(b.Title) {
			leakReason = fmt.Sprintf(
				"identical normalized title %q with exact-layer match and no hard signal (CONS-17 title leak)", t)
		}
		if leakReason != "" {
			durA, durB, known := triageDurations(a, b)
			switch {
			case !known:
				return TriageClassUnknown, "title-leak shape with an unknown or unreliable runtime on one side; a leak cannot be told from a duplicate"
			case durationsAgree(durA, durB):
				return TriageClassGenuine, fmt.Sprintf("title-leak shape but the runtimes agree within 2%% (%ds vs %ds): the same audio, not a leak", durA, durB)
			case durationMultiple(durA, durB) > 1:
				return TriageClassUnknown, fmt.Sprintf("title-leak shape but one runtime is %dx the other within 2%% (%ds vs %ds): one book likely holds the same file more than once; review, do not purge", durationMultiple(durA, durB), durA, durB)
			}
			return TriageClassTitleLeak, leakReason
		}
	}

	// 5. Pre-T015 (no ScoreBreakdown) or unclassifiable mixed signals.
	if c.ScoreBreakdown == nil {
		return TriageClassUnknown, "pre-T015 candidate, no ScoreBreakdown"
	}
	return TriageClassUnknown, fmt.Sprintf("layer=%s, no hard signal, signals=%s", c.Layer, signalList(c))
}

// overlapMinFileSeconds keeps short files (intros, silence, credits) out of the
// matched-length overlap: many unrelated books carry a 30-second intro.
const overlapMinFileSeconds = 60

// overlapLengthToleranceSec is how close two files' lengths must be to count
// as the same recording in the matched-length overlap.
const overlapLengthToleranceSec = 1

// fileOverlap names the evidence that two books hold the same audio, or "".
// It is either a shared content hash, or files of matching length (each file
// of the shorter book paired with at most one of the other's) covering at
// least half of the shorter book's measured runtime.
func fileOverlap(fa, fb []database.BookFile) string {
	if len(fa) == 0 || len(fb) == 0 {
		return ""
	}
	hashes := make(map[string]bool, len(fa))
	for i := range fa {
		if h := fa[i].FileHash; h != "" {
			hashes[h] = true
		}
	}
	for i := range fb {
		if h := fb[i].FileHash; h != "" && hashes[h] {
			return "the books share an audio file (same content hash)"
		}
	}

	lengths := func(fs []database.BookFile) (all []int, total int) {
		for i := range fs {
			if fs[i].Duration == nil || *fs[i].Duration <= 0 {
				continue
			}
			d := *fs[i].Duration
			total += d
			if d >= overlapMinFileSeconds {
				all = append(all, d)
			}
		}
		return all, total
	}
	la, ta := lengths(fa)
	lb, tb := lengths(fb)
	short, long, shortTotal := la, lb, ta
	if tb < ta {
		short, long, shortTotal = lb, la, tb
	}
	if shortTotal <= 0 || len(short) == 0 {
		return ""
	}
	used := make([]bool, len(long))
	matched := 0
	for _, d := range short {
		for j, e := range long {
			if used[j] {
				continue
			}
			if diff := d - e; diff >= -overlapLengthToleranceSec && diff <= overlapLengthToleranceSec {
				used[j] = true
				matched += d
				break
			}
		}
	}
	if 2*matched >= shortTotal {
		return fmt.Sprintf("files of matching length cover %d%% of the shorter book (%ds of %ds)",
			matched*100/shortTotal, matched, shortTotal)
	}
	return ""
}

// leakDurationTolerance is the runtime agreement that marks a pair as the same
// audio: dedup's own duration-match tolerance (durationMatchTolerance, 2%).
const leakDurationTolerance = 0.02

// maxDuplicateFileMultiple bounds durationMultiple: a book holding the same
// audio file two or three times is the shape seen on prod (2026-12-07 sample:
// 7 of 24 sampled title_leak pairs were real duplicates whose runtimes were
// exactly 2x apart, "01 X 2.mp3" + "01 X 3.mp3"). Larger ratios are far more
// often a whole work against one of its parts.
const maxDuplicateFileMultiple = 3

// durationMultiple returns k (2..maxDuplicateFileMultiple) when the longer
// runtime is k times the shorter within leakDurationTolerance, else 0.
func durationMultiple(x, y int) int {
	lo, hi := x, y
	if lo > hi {
		lo, hi = hi, lo
	}
	if lo <= 0 {
		return 0
	}
	for k := 2; k <= maxDuplicateFileMultiple; k++ {
		if durationsAgree(k*lo, hi) {
			return k
		}
	}
	return 0
}

// sharedIdentifier names an ISBN-10, ISBN-13 or ASIN both books carry, or "".
func sharedIdentifier(a, b *database.Book) string {
	same := func(x, y *string) bool {
		if x == nil || y == nil {
			return false
		}
		nx := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(*x), "-", ""))
		ny := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(*y), "-", ""))
		return nx != "" && nx == ny
	}
	switch {
	case same(a.ISBN13, b.ISBN13):
		return "ISBN-13 " + *a.ISBN13
	case same(a.ISBN10, b.ISBN10):
		return "ISBN-10 " + *a.ISBN10
	case same(a.ASIN, b.ASIN):
		return "ASIN " + *a.ASIN
	}
	return ""
}

// triageDurations returns both runtimes in seconds and whether both are known
// and trustworthy (positive and not a CONS-17 milliseconds-as-seconds suspect).
func triageDurations(a, b *database.Book) (int, int, bool) {
	durA, durB := 0, 0
	if a.Duration != nil {
		durA = *a.Duration
	}
	if b.Duration != nil {
		durB = *b.Duration
	}
	known := durA > 0 && durB > 0 && !isCons17Suspect(a) && !isCons17Suspect(b)
	return durA, durB, known
}

func durationsAgree(x, y int) bool {
	lo, hi := x, y
	if lo > hi {
		lo, hi = hi, lo
	}
	return float64(hi-lo) <= leakDurationTolerance*float64(hi)
}

// normalizedLeakTitle canonicalizes a title for the title-leak identity check:
// lowercase with whitespace runs collapsed. Deliberately conservative — no
// punctuation stripping, no fuzzy distance — because a title_leak verdict is
// purgeable and must only fire on verified title identity.
func normalizedLeakTitle(t string) string {
	return strings.Join(strings.Fields(strings.ToLower(t)), " ")
}

func isTriageStub(b *database.Book) bool {
	if b.FileSize != nil && *b.FileSize < minPlausibleAudioBytes {
		dur := 0
		if b.Duration != nil {
			dur = *b.Duration
		}
		if dur < 5 {
			return true
		}
	}
	return false
}

func hasHardSignal(c database.DedupCandidate) bool {
	if c.ScoreBreakdown == nil {
		return false
	}
	for _, sig := range c.ScoreBreakdown.Signals {
		switch sig.Kind {
		case unified.SigExactFile, unified.SigISBNASIN, unified.SigMetaSrcHash, unified.SigExactAcoustID:
			return true
		}
		if exactContentRuleName(sig) != "" {
			return true
		}
	}
	return false
}

// exactContentRuleName names a content-based exact rule recorded on the row
// (dedup's exact_rule provenance signal), or "" for any other signal. A pair
// the exact layer created on identical bytes, a shared ISBN/ASIN or a shared
// metadata record is hard evidence even when it has no composed score, so it
// must never fall through to the purgeable title_leak class.
func exactContentRuleName(sig unified.Signal) string {
	if sig.Kind != unified.SigExactRule {
		return ""
	}
	switch sig.Rule {
	case dedup.ExactRuleFileHash:
		return "exact file-hash match"
	case dedup.ExactRuleISBNASIN:
		return "ISBN/ASIN match"
	case dedup.ExactRuleMetadataHash:
		return "same metadata source hash"
	}
	return ""
}

func hardSignalName(c database.DedupCandidate) string {
	if c.ScoreBreakdown == nil {
		return ""
	}
	for _, sig := range c.ScoreBreakdown.Signals {
		switch sig.Kind {
		case unified.SigExactFile:
			return "exact file-hash match"
		case unified.SigISBNASIN:
			return "ISBN/ASIN match"
		case unified.SigMetaSrcHash:
			return "same metadata source hash"
		case unified.SigExactAcoustID:
			return "exact AcoustID match"
		}
		if name := exactContentRuleName(sig); name != "" {
			return name
		}
	}
	return ""
}

// isCons17Suspect returns true when a book's stored duration looks like it was
// saved in milliseconds rather than seconds (CONS-17 iTunes-importer bug) and
// the duration-reextract op has not yet corrected it.
func isCons17Suspect(b *database.Book) bool {
	return b.Duration != nil &&
		*b.Duration > maxPlausibleAudioSeconds &&
		b.DurationVerifiedAt == nil
}

func checkFragment(_ database.DedupCandidate, a, b *database.Book) (TriageClass, string, bool) {
	// Guard: if either book looks like a CONS-17 ms-stored-as-seconds victim, the
	// raw duration numbers are unreliable — skip fragment classification entirely
	// and let the caller fall through to unknown.
	if isCons17Suspect(a) || isCons17Suspect(b) {
		return "", "", false
	}

	durA, durB := 0, 0
	if a.Duration != nil {
		durA = *a.Duration
	}
	if b.Duration != nil {
		durB = *b.Duration
	}
	if durA <= 0 || durB <= 0 {
		return "", "", false
	}
	lo, hi := durA, durB
	if lo > hi {
		lo, hi = hi, lo
	}
	ratio := float64(lo) / float64(hi)
	if ratio < 0.05 {
		shortID := a.ID
		if durB < durA {
			shortID = b.ID
		}
		return TriageClassFragment, fmt.Sprintf(
			"duration ratio %.1f%% (short book %s, %ds vs %ds) — CONS-FRAG artifact",
			math.Round(ratio*1000)/10, shortID, lo, hi,
		), true
	}
	return "", "", false
}

func signalList(c database.DedupCandidate) string {
	if c.ScoreBreakdown == nil {
		return "(none)"
	}
	var kinds []string
	for _, sig := range c.ScoreBreakdown.Signals {
		kinds = append(kinds, string(sig.Kind))
	}
	if len(kinds) == 0 {
		return "(none)"
	}
	return strings.Join(kinds, ",")
}

// dedupExactTriageParams are the JSON parameters accepted by
// maintenance.dedup-exact-triage.
type dedupExactTriageParams struct {
	// Apply, if true, dismisses every purgeable candidate (stub/stale)
	// via UpdateCandidateStatus(id, "dismissed"). Default false — the
	// original report-only contract is preserved: no candidates are
	// modified, and the report's PurgeableCount communicates what WOULD be
	// dismissed.
	Apply bool `json:"apply"`
}

// --- op definition ---

// dedupExactTriageEnv is what the core needs from its engine (rules R2 and R10).
type dedupExactTriageEnv struct {
	t6g4Base
}

// dedupExactTriageNativeParams carries HEAD's apply flag (and the other two
// mode keys) only so a start request that still sends one is refused: the native
// run's mode comes from the start request (apply is true exactly in a live
// run), never from a param.
type dedupExactTriageNativeParams struct {
	t6g4ModeKeys
}

// dedupExactTriageKind is the native shell (rule R2 item 3). It has a preview, so
// there is no Live-only error: a preview classifies and dismisses nothing.
func (p *Plugin) dedupExactTriageKind(deps t6g4Deps, sched *tasks.Schedule) tasks.Definition {
	return tasks.Task(dedupExactTriageKind, tasks.TaskSpec[dedupExactTriageNativeParams, TriageReport]{
		Title: "Dedup exact-pending triage (dry-run / apply)",
		Help:  "Classifies all pending exact-layer dedup candidates into 6 populations (genuine/stale/stub/fragment/title_leak/unknown) and reports counts. A preview (the default) deletes nothing. Started in live mode, it dismisses every purgeable candidate (stale/stub) via a status update; genuine/fragment/title_leak/unknown candidates are never touched.",
		// Dismissing a candidate is a status update on a dedup candidate row,
		// which lives in the embedding store.
		Effects: tasks.Writes(t6g4Res(ops.ResEmbeddings)...),
		Perms:   taskkit.Scheduled(tasks.Permissions{Start: t6g4StartRequirement(), Manage: taskmanage.Requirement()}, sched),
		// FromZero after a restart: apply only sets pending candidates to dismissed, so a
		// re-run skips the ones already dismissed.
		Resume:         tasks.ResumeFromZero,
		Priority:       tasks.PriorityLow,
		ConcurrencyKey: tasks.Key("books.maintenance.dedup-exact-triage"),
		Timeout:        30 * time.Minute,
		Schedule:       sched,
		Ready:          []tasks.ReadySignal{t6g4SignalMemDB},
		Run: func(rc *tasks.RC, in dedupExactTriageNativeParams) (TriageReport, error) {
			if err := t6g4RefuseModeKeys(rc.Kind(), in.t6g4ModeKeys); err != nil {
				return TriageReport{}, err
			}
			base, err := t6g4NativeBase(rc, deps, true)
			if err != nil {
				return TriageReport{}, err
			}
			return p.runDedupExactTriageCore(rc.Context(), dedupExactTriageParams{Apply: base.Live}, dedupExactTriageEnv{t6g4Base: base})
		},
	})
}

// runDedupExactTriageCore is HEAD's body (rule R2 item 1). A preview reads through
// env.Store; only an applying run reaches env.Writer, so a preview can never
// dismiss a candidate.
func (p *Plugin) runDedupExactTriageCore(ctx context.Context, params dedupExactTriageParams, env dedupExactTriageEnv) (TriageReport, error) {
	if !env.Store.HasDedupEngine() {
		env.Log(slog.LevelInfo, "Dedup engine not initialized, skipping exact triage")
		return TriageReport{}, nil
	}

	if params.Apply {
		env.Log(slog.LevelInfo, "Starting exact-pending dedup triage (apply=true — purgeable candidates will be dismissed)")
	} else {
		env.Log(slog.LevelInfo, "Starting exact-pending dedup triage (dry-run — no deletes)")
	}
	env.Progress(0, 0, "Scanning candidates…")

	var (
		report *TriageReport
		err    error
	)
	if params.Apply {
		report, err = env.Writer.DedupTriageApply(ctx)
	} else {
		report, err = env.Store.DedupTriagePreview(ctx)
	}
	if err != nil {
		return TriageReport{}, fmt.Errorf("triage scan: %w", err)
	}

	env.Progress(report.TotalScanned, report.TotalScanned, "Classification complete")

	// Log per-population summaries.
	for _, cls := range []TriageClass{
		TriageClassGenuine, TriageClassStale, TriageClassStub, TriageClassFragment, TriageClassTitleLeak, TriageClassUnknown,
	} {
		pop := report.Populations[cls]
		action := "KEEP"
		if purgeableClasses[cls] {
			action = "purgeable"
		}
		env.Log(slog.LevelInfo,
			fmt.Sprintf("%-12s  %5d candidates  [%s]", string(cls), pop.Count, action),
		)
	}

	env.Log(slog.LevelInfo, fmt.Sprintf(
		"Summary: total=%d  purgeable=%d  keep=%d  review=%d  dismissed=%d",
		report.TotalScanned, report.PurgeableCount, report.KeepCount, report.ReviewCount, report.DismissedCount,
	))

	// Emit the full report as a structured log entry so the UI can surface it.
	reportJSON, _ := json.MarshalIndent(report, "", "  ")
	env.Log(slog.LevelInfo, "Triage report (JSON)", slog.String("report", string(reportJSON)))

	return *report, nil
}
