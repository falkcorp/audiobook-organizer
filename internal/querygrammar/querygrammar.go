// file: internal/querygrammar/querygrammar.go
// guid: 9b2e4c71-0f3a-4d6e-8a15-7c3d9e2f1b40

// Package querygrammar is the ONE value grammar behind the Library search bar
// and the Review → Metadata Title filter (owner decision 2026-10-06: one
// syntax, standard RE2 regex, so everyone already knows how to use it).
//
// A field value is one of:
//
//	word          case-insensitive substring
//	"two words"   literal substring (quotes switch every operator off)
//	/RE2/         RE2 regex, case-insensitive by default ((?-i) opts out)
//	a*  *a  *a*   glob on the WHOLE (trimmed) value; only * is a wildcard
//	*             the value is non-empty
//
// and, for numeric fields, ParseNumericExprUnits's comparisons and ranges.
//
// A regex or glob is run over at most the first 16 KB of a field
// (MaxPatternInputBytes); a substring is matched against all of it. On a field
// longer than that, a pattern never sees past the cut, so:
//   - a row whose only match lies past 16 KB is not found, and a negated
//     filter therefore keeps it;
//   - a pattern whose answer depends on how the field ENDS (a $ or \z, a (?m)$,
//     a \b or \B, a glob that does not end in *) cannot be answered from a cut
//     field when its match lands at the cut: the cut point is not the end.
//     Budget.Match refuses the whole search with an *InexactError, naming the
//     book, rather than answer true for a field that may not end that way. A
//     regex match that ends before the cut is exact and is not refused; a
//     glob match never is (a glob is anchored to the end of what it sees).
//
// Known blind spot: because a pattern never sees past the cut, a pattern
// anchored to the END ($, \z, or a glob such as *the end) can never match a
// field over 16 KB, whatever the field ends with. Its non-match is reported as
// exact (refusing it would refuse every $ search in a library with one long
// description), so a negated filter such as -description:*the end keeps every
// such row. Follow-up: also run end-anchored patterns over the field's last
// 16 KB (todo.d).
//
// Every malformed value is an ERROR, never a pattern that matches nothing or
// everything: a bad filter that silently answers "0 books" reads as a fact
// about the library, which is the defect this package exists to end.
//
// So is a value too large to evaluate safely (MaxTextValueBytes,
// MaxPatternInst). A text value is typed by whoever is searching and matched
// against every row of a library-sized scan, and RE2's linear-time guarantee
// is linear in the program size times the input: before these limits,
// /(?:.?){1000}zzz/ took 23.5 s over 40,000 titles and a 30 KB pattern
// (accepted, under the 1 MB header limit) 2 m 10 s. The size limits refuse
// the absurd values; a value under them can still be slow over a whole
// library, so every caller that scans one also gives the scan a Budget
// (budget.go) and refuses the search when it is spent.
package querygrammar

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"
)

// Limits on a text value. Both refuse the value with an error (a 400 at the
// HTTP boundary), never truncate it. They do NOT bound how long a search
// takes; Budget (budget.go) does that. Their job is to refuse, in
// microseconds, programs too large to be a real search, and to keep ONE match
// short enough that a Budget, which can only stop between matches, stops
// close to its limit.
//
// Measured on an M1 Max (one match, (?i) prefix included in the count):
//
//	pattern              instructions  85-char title  3.7 KB description
//	.{100,}                       103          8 ns          70 µs
//	.{120}                        122          6 ns          89 µs
//	.{250}                        252          6 ns         387 µs
//	(.*){100}                     402          4 µs          15 µs
//	(?:.?){120}zzz                245        158 µs         7.9 ms
//	(?:\pL?){120}zzz              245        258 µs          11 ms
//	(.*){250}                   1,002         15 µs          12 µs
//	(?:.?){1000}zzz             2,005        1.1 ms           43 ms
//	(.*){1000}                  4,002         39 µs          35 µs
//
// MaxPatternInst = 500 accepts every cleanup search above that is under 500
// (.{100,} and .{120} find over-long titles) and refuses (.*){1000} and
// (?:.?){1000}zzz, which took 1.3 s and 23.5 s over 40,000 titles before
// these limits.
//
// The program size alone does not bound one match: the cost also grows with
// the length of the field, and nothing bounds a description's length. The
// worst program admitted, (?:\pL?){245}zzz (495 instructions), took 17.5 ms
// over 3.7 KB, 0.5 s over 100 KB and 5.1 s over 1 MB. So a regex or glob is
// run over at most the first MaxPatternInputBytes of a field. At 16 KB that
// program takes about 80 ms (measured: 22 ms at 4 KB, 41 ms at 8 KB, 79 ms
// at 16 KB, 183 ms at 32 KB), and a Budget, which can only stop between
// matches, overshoots its limit by at most that much.
const (
	// MaxTextValueBytes is the longest text value accepted, in bytes. A
	// title, author or series search term is a few dozen characters; 256
	// leaves room for a long literal or regex.
	MaxTextValueBytes = 256
	// MaxPatternInst is the largest compiled program (regexp/syntax
	// instructions, after Simplify expands counted repetition) a regex or a
	// wildcard may compile to.
	MaxPatternInst = 500
	// MaxPatternInputBytes is how much of a field a regex or glob sees: the
	// first 16 KB, cut back to a UTF-8 rune boundary. Every title, author,
	// series and nearly every description is shorter. On a longer field a
	// pattern does not see past the cut (a substring search still scans the
	// whole field), which has three consequences: a match that lies past the
	// cut is not found, so a NEGATED filter keeps the row; a match of a
	// pattern that depends on how the field ends ($, \z, (?m)$, \b, \B, a
	// glob with no trailing *) that lands at the cut is not trusted, because
	// the cut is not the end (TextMatcher.MatchExact; Budget.Match refuses
	// the search); and a pattern anchored to the END can never match a field
	// over this size, whatever the field ends with, so a negated filter keeps
	// every such row (blind spot; follow-up: also match the last 16 KB).
	MaxPatternInputBytes = 16 << 10
)

// CheckValueLength refuses a filter value over MaxTextValueBytes. CompileText
// applies it to every text value; a caller that compiles other kinds of value
// (numeric, duration) applies it first, so no kind of value reaches a parser,
// or an error message, at unbounded size.
func CheckValueLength(raw string) error {
	if len(raw) > MaxTextValueBytes {
		return fmt.Errorf("value is %d bytes long; the limit is %d (search for a shorter part of it)", len(raw), MaxTextValueBytes)
	}
	return nil
}

// checkProgramSize refuses an expression whose compiled program is larger
// than MaxPatternInst instructions. expr has already compiled with regexp, so
// a parse error here cannot happen; it is reported rather than ignored all
// the same.
func checkProgramSize(expr string) error {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return fmt.Errorf("invalid pattern: %s", regexErrorReason(err))
	}
	prog, err := syntax.Compile(re.Simplify())
	if err != nil {
		return fmt.Errorf("invalid pattern: %s", regexErrorReason(err))
	}
	if n := len(prog.Inst); n > MaxPatternInst {
		return fmt.Errorf("the pattern is too complex to run over the library (%d instructions; the limit is %d) — simplify it: fewer * wildcards, no large counted repeats such as {100}, no nested optional groups", n, MaxPatternInst)
	}
	return nil
}

// Kind is the form a text value was written in.
type Kind int

const (
	// KindSubstring is a plain or quoted case-insensitive substring.
	KindSubstring Kind = iota
	// KindGlob is a value containing * (unquoted).
	KindGlob
	// KindRegex is a /…/ value (unquoted).
	KindRegex
	// KindNonEmpty is a value made only of * — "the field has a value".
	KindNonEmpty
)

// TextMatcher is a compiled text value. Compile it once per request and call
// Match per row; it is safe for concurrent use.
type TextMatcher struct {
	Raw    string
	Kind   Kind
	needle string         // Fold(raw), KindSubstring
	re     *regexp.Regexp // KindGlob, KindRegex
	// endSensitive: whether a match depends on where the field ENDS (an end
	// anchor, a word boundary, a glob with no trailing *). Such a match found
	// in a field that was cut at MaxPatternInputBytes is not trustworthy.
	endSensitive bool // KindGlob, KindRegex
}

// IsRegexForm reports whether an unquoted value is written as a regex, i.e.
// starts with "/". Used to route values and to word error messages.
func IsRegexForm(raw string, quoted bool) bool {
	return !quoted && strings.HasPrefix(raw, "/")
}

// IsPlainLiteral reports whether a value carries no operator at all — no
// regex, glob, comparison or range — so a caller may safely treat it as an
// exact/substring literal (e.g. push it down to an exact-match index).
func IsPlainLiteral(raw string, quoted bool) bool {
	if quoted {
		return true
	}
	if IsRegexForm(raw, false) || strings.Contains(raw, "*") {
		return false
	}
	return !LooksLikeComparison(raw)
}

// CompileText compiles a text value. quoted is true when the user wrote the
// value in double quotes, which makes it a literal substring.
func CompileText(raw string, quoted bool) (*TextMatcher, error) {
	if raw == "" {
		return nil, errors.New("empty value")
	}
	if err := CheckValueLength(raw); err != nil {
		return nil, err
	}
	if quoted {
		return &TextMatcher{Raw: raw, Kind: KindSubstring, needle: Fold(raw)}, nil
	}
	if IsRegexForm(raw, false) {
		re, err := compileRegexForm(raw)
		if err != nil {
			return nil, err
		}
		return &TextMatcher{Raw: raw, Kind: KindRegex, re: re, endSensitive: regexEndSensitive(re.String())}, nil
	}
	if strings.Contains(raw, "*") {
		if strings.Trim(raw, "*") == "" {
			return &TextMatcher{Raw: raw, Kind: KindNonEmpty}, nil
		}
		parts := strings.Split(raw, "*")
		for i, p := range parts {
			parts[i] = regexp.QuoteMeta(p)
		}
		expr := `(?is)^` + strings.Join(parts, ".*") + `$`
		re, err := compilePattern(expr)
		if err != nil { // unreachable: every piece is QuoteMeta'd
			return nil, fmt.Errorf("invalid wildcard: %s", regexErrorReason(err))
		}
		if err := checkProgramSize(expr); err != nil {
			return nil, err
		}
		// `a*` and `*a*` ignore how the field ends (the trailing * takes the
		// rest); `*a` and `a*b` do not.
		return &TextMatcher{Raw: raw, Kind: KindGlob, re: re, endSensitive: !strings.HasSuffix(raw, "*")}, nil
	}
	return &TextMatcher{Raw: raw, Kind: KindSubstring, needle: Fold(raw)}, nil
}

// Test hooks: unset in production. Atomic, like the slot pool, so a test can
// install one while another goroutine compiles or matches.
var (
	compileHook    atomic.Pointer[func(expr string)]
	matchInputHook atomic.Pointer[func(n int)]
)

// compilePattern is regexp.Compile for every user regex and glob, so the
// compile hook sees each one.
func compilePattern(expr string) (*regexp.Regexp, error) {
	if hook := compileHook.Load(); hook != nil {
		(*hook)(expr)
	}
	return regexp.Compile(expr)
}

// patternInput is the input a regex or glob is about to run over, reported to
// the match input hook.
func patternInput(in string) string {
	if hook := matchInputHook.Load(); hook != nil {
		(*hook)(len(in))
	}
	return in
}

// SetCompileHookForTesting calls hook with every regex or glob expression
// CompileText compiles, returning a func that restores the previous hook. A
// test counts the calls to prove a value was refused before any compile work.
// Tests only.
func SetCompileHookForTesting(hook func(expr string)) (restore func()) {
	prev := compileHook.Swap(&hook)
	return func() { compileHook.Store(prev) }
}

// SetMatchInputHookForTesting calls hook with the length of every input a
// regex or glob match runs over (after the MaxPatternInputBytes cut),
// returning a func that restores the previous hook. Tests only.
func SetMatchInputHookForTesting(hook func(n int)) (restore func()) {
	prev := matchInputHook.Swap(&hook)
	return func() { matchInputHook.Store(prev) }
}

// compileRegexForm compiles "/pattern/" as a case-insensitive RE2 regex.
func compileRegexForm(raw string) (*regexp.Regexp, error) {
	closeIdx := closingSlash(raw)
	if closeIdx < 0 {
		return nil, errors.New("regex has no closing /; close it (e.g. /^\\s*\\p{L}/) or quote the value to search for a literal slash")
	}
	if closeIdx != len(raw)-1 {
		return nil, fmt.Errorf("unexpected %q after the closing / of the regex; flags are not supported (regex is case-insensitive by default, use (?-i) to opt out)", ShortToken(raw[closeIdx+1:]))
	}
	pattern := raw[1:closeIdx]
	if pattern == "" {
		return nil, errors.New("empty regex //")
	}
	expr := "(?i)" + pattern
	re, err := compilePattern(expr)
	if err != nil {
		msg := regexErrorReason(err)
		if strings.Contains(pattern, "(?=") || strings.Contains(pattern, "(?!") ||
			strings.Contains(pattern, "(?<=") || strings.Contains(pattern, "(?<!") {
			msg += " — RE2 has no lookahead/lookbehind; exclude with a negated filter instead, e.g. -title:/^\\s*\\d/"
		}
		return nil, fmt.Errorf("invalid regex: %s", msg)
	}
	if err := checkProgramSize(expr); err != nil {
		return nil, err
	}
	return re, nil
}

// cutPatternInput is the part of a field a regex or glob is run over: all
// of it up to MaxPatternInputBytes, else the first MaxPatternInputBytes cut
// back to a UTF-8 rune boundary (at most utf8.UTFMax-1 bytes back, so
// a field of invalid bytes still keeps nearly all of its 16 KB). cut reports
// whether any of s was left out.
func cutPatternInput(s string) (in string, cut bool) {
	if len(s) <= MaxPatternInputBytes {
		return s, false
	}
	end := MaxPatternInputBytes
	for i := 0; i < utf8.UTFMax-1 && !utf8.RuneStart(s[end]); i++ {
		end--
	}
	return s[:end], true
}

// regexEndSensitive reports whether a compiled expression can match
// differently depending on where the input ends: it holds an end-of-text or
// end-of-line anchor, or a word boundary (which looks at the next byte).
func regexEndSensitive(expr string) bool {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil { // cannot happen: expr compiled; refuse to trust the match
		return true
	}
	var walk func(*syntax.Regexp) bool
	walk = func(n *syntax.Regexp) bool {
		switch n.Op {
		case syntax.OpEndText, syntax.OpEndLine, syntax.OpWordBoundary, syntax.OpNoWordBoundary:
			return true
		}
		return slices.ContainsFunc(n.Sub, walk)
	}
	return walk(re)
}

// regexErrorReason is why regexp refused a pattern, WITHOUT the pattern:
// regexp's own message quotes the offending expression, which can be most of
// a 256-byte value, and every caller already names the value it refused
// (shortened with ShortToken). The offending fragment is kept when short.
func regexErrorReason(err error) string {
	var se *syntax.Error
	if !errors.As(err, &se) {
		return "the pattern does not compile"
	}
	if se.Expr == "" {
		return string(se.Code)
	}
	if len(se.Expr) > 24 {
		return string(se.Code)
	}
	return fmt.Sprintf("%s: %s", se.Code, se.Expr)
}

// closingSlash returns the index of the first unescaped "/" after position 0,
// or -1.
func closingSlash(raw string) int {
	for i := 1; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			i++ // skip the escaped character
		case '/':
			return i
		}
	}
	return -1
}

// Fold is the form a plain or quoted value and the field are compared in: lower
// case, with curly quotes written straight. Titles come with either kind and a
// phone keyboard types the curly one, so "can’t hurt" has to find "Can't Hurt Me".
// A regex or a glob sees the field as written.
func Fold(s string) string {
	s = strings.ToLower(s)
	if !strings.Contains(s, "\u2018") && !strings.Contains(s, "\u2019") &&
		!strings.Contains(s, "\u201c") && !strings.Contains(s, "\u201d") {
		return s
	}
	return curlyQuotes.Replace(s)
}

var curlyQuotes = strings.NewReplacer("\u2018", "'", "\u2019", "'", "\u201c", `"`, "\u201d", `"`)

// Match reports whether s satisfies the value. It is MatchExact without the
// exactness: use MatchExact (or Budget.Match, which refuses the search) where
// a wrong true must not pass.
//
// A regex or glob sees at most the first MaxPatternInputBytes of s.
func (m *TextMatcher) Match(s string) bool {
	matched, _ := m.MatchExact(s)
	return matched
}

// MatchExact is Match plus whether the answer can be trusted. exact is false
// only when s was cut at MaxPatternInputBytes AND the pattern matched AND its
// answer depends on how the field ends (see the package doc): the cut point
// stands in for an end the field does not have there. For a regex that is
// decided by where the match landed (a match that ends before the cut did not
// depend on the cut); a glob is anchored to the end of its input, so any
// match of an end-sensitive glob on a cut field is unknown. A cut field that
// did not match is reported exact (true): a match past the cut is the
// documented 16 KB limit, not an unknown (an end-anchored pattern can never
// match a field over 16 KB; see the package doc).
func (m *TextMatcher) MatchExact(s string) (matched, exact bool) {
	switch m.Kind {
	case KindRegex:
		in, cut := cutPatternInput(s)
		in = patternInput(in)
		if cut && m.endSensitive {
			// Judge by where the leftmost match LANDED, not by the pattern
			// alone: every assertion RE2 checked for that match sits at or
			// before loc[1]. If loc[1] < len(in) a \b or \B read a real byte
			// (the cut is on a rune boundary), a $ or \z cannot have held
			// (they only hold at len(in)) and a (?m)$ held at a real \n, so
			// the match is the same on the whole field. A match that ends
			// exactly at the cut may have leaned on the cut, so it is unknown.
			loc := m.re.FindStringIndex(in)
			return loc != nil, loc == nil || loc[1] < len(in)
		}
		return m.re.MatchString(in), true
	case KindGlob:
		in, cut := cutPatternInput(strings.TrimSpace(s))
		matched = m.re.MatchString(patternInput(in))
		return matched, !(cut && matched && m.endSensitive)
	case KindNonEmpty:
		return strings.TrimSpace(s) != "", true
	default:
		return strings.Contains(Fold(s), m.needle), true
	}
}

// Comparison is a parsed numeric comparison or inclusive range.
type Comparison struct {
	Op     string // ">", ">=", "<", "<=", "==", "!=", "range"
	Lo, Hi float64
}

// LooksLikeComparison reports whether a value is written as a numeric
// comparison (leading operator) or a bracketed range.
func LooksLikeComparison(raw string) bool {
	v := strings.TrimSpace(raw)
	if v == "" {
		return false
	}
	switch v[0] {
	case '>', '<', '=', '!':
		return true
	case '[':
		return strings.HasSuffix(v, "]")
	}
	return false
}

// IsNumber reports whether raw is a bare decimal number.
func IsNumber(raw string) bool {
	_, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	return err == nil
}

// NumberParser parses one operand of a numeric expression, applying a
// field's units (see ParseBytes, ParseKbps, ParseHz). nil = plain number.
type NumberParser func(s string) (float64, error)

// ParseNumericExprUnits parses a numeric filter value with a per-field unit
// parser for every operand: file_size:>20mb, bitrate:<64k,
// sample_rate:[22khz TO 48khz]. A nil parser means plain numbers.
//
//	>2020  >=4.5  <64  <=3  =2019  ==2019  !=2019  2019 (equality)
//	[2015 TO 2020]  [* TO 64]  [2015 TO *]   (inclusive; * = open side)
//
// It is the same comparison grammar the duration filter has used since
// 2026-09-27 (ops > >= < <= == != =, [a TO b] with * open), generalised.
func ParseNumericExprUnits(raw string, num NumberParser) (Comparison, error) {
	if num == nil {
		num = plainNumber
	}
	parseNum := func(s, raw string) (float64, error) {
		v, err := num(strings.TrimSpace(s))
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, fmt.Errorf("%q is not a valid value in %q (use e.g. >2020, <=64, [2015 TO 2020])", ShortToken(strings.TrimSpace(s)), ShortToken(raw))
		}
		return v, nil
	}
	e := strings.TrimSpace(raw)
	if strings.HasPrefix(e, "[") {
		if !strings.HasSuffix(e, "]") {
			return Comparison{}, fmt.Errorf("range %q has no closing ]; use [2015 TO 2020]", ShortToken(raw))
		}
		inner := strings.Fields(e[1 : len(e)-1])
		if len(inner) != 3 || !strings.EqualFold(inner[1], "TO") {
			return Comparison{}, fmt.Errorf("invalid range %q; use [2015 TO 2020] (* leaves a side open)", ShortToken(raw))
		}
		out := Comparison{Op: "range", Lo: math.Inf(-1), Hi: math.Inf(1)}
		if inner[0] != "*" {
			v, err := parseNum(inner[0], raw)
			if err != nil {
				return Comparison{}, err
			}
			out.Lo = v
		}
		if inner[2] != "*" {
			v, err := parseNum(inner[2], raw)
			if err != nil {
				return Comparison{}, err
			}
			out.Hi = v
		}
		if out.Lo > out.Hi {
			return Comparison{}, fmt.Errorf("range %q is empty: the low end is above the high end", ShortToken(raw))
		}
		return out, nil
	}
	op, rest := "==", e
	for _, p := range []string{">=", "<=", "!=", "==", ">", "<", "="} {
		if strings.HasPrefix(e, p) {
			op, rest = p, e[len(p):]
			break
		}
	}
	if op == "=" {
		op = "=="
	}
	v, err := parseNum(rest, raw)
	if err != nil {
		return Comparison{}, err
	}
	return Comparison{Op: op, Lo: v, Hi: v}, nil
}

func plainNumber(s string) (float64, error) {
	return strconv.ParseFloat(strings.TrimSpace(s), 64)
}

// unitNumber parses "<number><suffix>" where suffix (case-insensitive) is a
// key of mult; an empty suffix is allowed when "" is a key.
func unitNumber(s string, mult map[string]float64) (float64, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	i := len(t)
	for i > 0 && (t[i-1] < '0' || t[i-1] > '9') && t[i-1] != '.' {
		i--
	}
	m, ok := mult[t[i:]]
	if !ok {
		return 0, fmt.Errorf("unknown unit %q", ShortToken(t[i:]))
	}
	v, err := strconv.ParseFloat(t[:i], 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid number %q", ShortToken(s))
	}
	return v * m, nil
}

var byteUnits = map[string]float64{
	"": 1, "b": 1,
	"k": 1 << 10, "kb": 1 << 10,
	"m": 1 << 20, "mb": 1 << 20,
	"g": 1 << 30, "gb": 1 << 30,
	"t": 1 << 40, "tb": 1 << 40,
}

// ParseBytes parses a size in bytes; k/kb/m/mb/g/gb/t/tb are 1024-based
// (20mb = 20*1024*1024). A bare number is bytes.
func ParseBytes(s string) (float64, error) { return unitNumber(s, byteUnits) }

// ParseKbps parses a bitrate in kbps; "k" and "kbps" suffixes are optional.
func ParseKbps(s string) (float64, error) {
	return unitNumber(s, map[string]float64{"": 1, "k": 1, "kbps": 1})
}

// ParseHz parses a sample rate in Hz; "hz" and "khz" (x1000) are accepted.
func ParseHz(s string) (float64, error) {
	return unitNumber(s, map[string]float64{"": 1, "hz": 1, "khz": 1000})
}

// Match reports whether x satisfies the comparison.
func (c Comparison) Match(x float64) bool {
	switch c.Op {
	case ">":
		return x > c.Lo
	case ">=":
		return x >= c.Lo
	case "<":
		return x < c.Lo
	case "<=":
		return x <= c.Lo
	case "!=":
		return x != c.Lo
	case "range":
		return x >= c.Lo && x <= c.Hi
	default:
		return x == c.Lo
	}
}

// MatchAny evaluates the comparison over every known value of a field (a book
// has two years). An empty set — the value is unknown — matches NOTHING, not
// even "!=", so an unprobed or unset field is neither included nor excluded
// by a comparison. "!=" requires every value to differ; every other operator
// needs one value to satisfy it.
func (c Comparison) MatchAny(values []float64) bool {
	if len(values) == 0 {
		return false
	}
	if c.Op == "!=" {
		return !slices.Contains(values, c.Lo)
	}
	return slices.ContainsFunc(values, c.Match)
}
