// file: internal/search/bleve_translator.go
// guid: 9c2a4f1d-5b3e-4f70-a7d6-2e8c0f1b9a47
//
// AST → Bleve query translator (spec DES-1 v1.1). Walks the AST
// produced by ParseQuery and emits a bleve/v2 query.Query suitable
// for passing to BleveIndex.SearchNative.
//
// Per-user fields (read_status, progress_pct, last_played) are NOT
// sent to Bleve — they're split off into a PerUserFilter list for
// Go-side post-filtering per spec 3.6 §5 + DES-1 v1.1 per-user
// deferred section.

package search

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/analysis"
	"github.com/blevesearch/bleve/v2/analysis/lang/en"
	unicodetok "github.com/blevesearch/bleve/v2/analysis/tokenizer/unicode"
	"github.com/blevesearch/bleve/v2/registry"
	"github.com/blevesearch/bleve/v2/search/query"
)

// PerUserFilter is a FieldNode that references per-user state
// (read_status, progress_pct, last_played). Translator collects
// these into a slice the caller applies after Bleve returns
// candidate book IDs.
//
// A filter is either one term (Node) or an alternation (Alternatives): a query
// like read_status:(finished|in_progress) is ONE filter that holds when ANY of the
// alternatives does, exactly as the same alternation does on an indexed field.
// MatchPerUserFilters ANDs across filters and ORs inside one.
type PerUserFilter struct {
	// Node is the single term. It is nil when Alternatives is set.
	Node *FieldNode
	// Alternatives, when not empty, replaces Node: the filter matches when at
	// least one of these terms does. Negated then means none of them.
	Alternatives []*FieldNode
	// Negated is true when this filter sat under a NotNode in the
	// AST. Go post-filter must invert the match.
	Negated bool
}

// perUserFieldSet is the set of field names routed to Go post-filter
// instead of Bleve. Spec 3.6 §5.
var perUserFieldSet = map[string]struct{}{
	"read_status":  {},
	"progress_pct": {},
	"last_played":  {},
	// The viewer's own stars (UserBookState.Rating), 0 to 5.
	"user_rating_overall":     {},
	"user_rating_story":       {},
	"user_rating_performance": {},
}

// TranslateAt converts an AST into a Bleve query plus any per-user filters.
// Returns an error if the AST references unknown operators or if a range can't
// be parsed as numeric.
//
// now is the instant relative date terms (date_added:>-7d) resolve against. A
// caller that also runs the per-user filters (MatchPerUserFilters) passes the
// same now to both, so one evaluation sees one instant.
//
// A query whose per-user terms sit under an OR with a sibling, or under a NOT over
// a group, cannot be expressed as the flat list this returns (the list is ANDed);
// TranslateAt refuses it with errPerUserNeedsRows rather than hand back a list that
// would be applied as the wrong boolean. TranslateQuery routes those to MixedQuery.
func TranslateAt(node Node, now time.Time) (query.Query, []PerUserFilter, error) {
	if node == nil {
		return bleve.NewMatchAllQuery(), nil, nil
	}
	if perUserNeedsTree(node) {
		return nil, nil, errPerUserNeedsRows
	}
	tc := &translateCtx{now: now}
	q, err := translateNode(node, tc, false)
	if err != nil {
		return nil, nil, err
	}
	if q == nil {
		// Only per-user filters — let Bleve return everything, Go
		// post-filter narrows.
		return bleve.NewMatchAllQuery(), tc.perUser, nil
	}
	return q, tc.perUser, nil
}

// translateCtx carries what one translation accumulates or needs: the per-user
// filters peeled off the AST, and the instant relative dates resolve against.
type translateCtx struct {
	perUser []PerUserFilter
	now     time.Time
	// leaf, when set, replaces the flat list: a per-user term is translated into the
	// index query it stands for (see MixedQuery) and returned in place, so the
	// surrounding AND, OR and NOT give it its boolean meaning. perUser stays empty.
	// The filter it receives is never Negated; a NOT is the translator's own.
	leaf func(PerUserFilter) query.Query
}

func translateNode(n Node, tc *translateCtx, negated bool) (query.Query, error) {
	switch v := n.(type) {
	case *AndNode:
		return translateAnd(v, tc, negated)
	case *OrNode:
		return translateOr(v, tc, negated)
	case *NotNode:
		return translateNot(v, tc, negated)
	case *FieldNode:
		return translateField(v, tc, negated)
	case *ValueAltNode:
		return translateValueAlt(v, tc, negated)
	case *FreeTextNode:
		return translateFreeText(v), nil
	default:
		return nil, fmt.Errorf("unknown AST node type %T", n)
	}
}

func translateAnd(n *AndNode, tc *translateCtx, negated bool) (query.Query, error) {
	var children []query.Query
	for _, c := range dropStopwordOnlyConjuncts(n.Children) {
		q, err := translateNode(c, tc, negated)
		if err != nil {
			return nil, err
		}
		if q != nil {
			children = append(children, q)
		}
	}
	if len(children) == 0 {
		return nil, nil
	}
	if len(children) == 1 {
		return children[0], nil
	}
	return bleve.NewConjunctionQuery(children...), nil
}

// stopwordDetector is the STOCK English analyzer, used here purely as an
// oracle for "is this word a stopword?" — never to analyze anything destined
// for the index.
//
// It deliberately no longer matches the index's own analyzer. The fields are
// mapped to bookTextAnalyzerName (bleve_index.go), which keeps stopwords so
// that quoted phrases can be exact. Detection must nevertheless keep answering
// the ORIGINAL question, and answering it with the field analyzer would be
// impossible: under that analyzer nothing is stopword-only, so
// dropStopwordOnlyConjuncts would stop firing and every unquoted query
// containing of/the/a would become strict. That would trade the phrase bug for
// a recall regression across most multi-word titles.
//
// So: index keeps stopwords (precision for quoted phrases), unquoted queries
// still drop them (recall unchanged). This split is the entire design, and it
// works only because this lookup is by NAME from the registry rather than from
// the field mapping. Do not "fix" it to follow the mapping.
//
// nil if the registry lookup ever fails; every caller treats nil as "cannot
// tell", which degrades to the old behaviour rather than to a wrong answer.
var stopwordDetector = func() analysis.Analyzer {
	a, err := registry.NewCache().AnalyzerNamed(en.AnalyzerName)
	if err != nil {
		return nil
	}
	return a
}()

// isStopwordOnly reports whether a term is an English stopword. Note this is
// now a statement about the ENGLISH LANGUAGE, not about the index: since the
// mapping switched to a stopword-preserving analyzer, such a term DOES appear
// in the term dictionary. It is still the right thing to drop from an unquoted
// conjunction — see dropStopwordOnlyConjuncts.
func isStopwordOnly(term string) bool {
	if stopwordDetector == nil || term == "" {
		return false
	}
	return len(stopwordDetector.Analyze([]byte(term))) == 0
}

// dropStopwordOnlyConjuncts removes free-text conjuncts that analyze to nothing,
// but ONLY when a real term remains.
//
// THE BUG (reported 2026-08-11, "shards of oblivion" finds nothing): the parser
// treats whitespace as AND, so a three-word query becomes a conjunction of three
// match queries. "of" is an English stopword, so the indexer never wrote it to
// any document's term dictionary — the conjunct can never be satisfied and takes
// the entire query down with it. Every multi-word title containing of/the/a/in
// was unfindable, which is a large share of book titles. Single-word searches
// worked, which is why this read as "spaces break search".
//
// The guard matters as much as the fix. A nil query from TranslateAt becomes
// MatchAll, so unconditionally dropping stopwords would make a search for "of"
// return the entire library. Requiring a surviving non-stopword term
// means this only ever fires on the broken case; an all-stopword query keeps its
// current behaviour exactly.
//
// Conjunction only. In a disjunction a stopword child contributes no hits and
// harms nothing, so OR is deliberately left alone.
func dropStopwordOnlyConjuncts(children []Node) []Node {
	kept := make([]Node, 0, len(children))
	dropped := 0
	for _, c := range children {
		if ft, ok := c.(*FreeTextNode); ok && !ft.Quoted && !ft.Fuzzy {
			// "Who ?*": a prefix of nothing but punctuation names no word either.
			// A lone * keeps its meaning, every book.
			if (!ft.Prefix && isStopwordOnly(ft.Value)) ||
				(ft.Prefix && ft.Value != "" && len(indexWords(ft.Value)) == 0) {
				dropped++
				continue
			}
		}
		kept = append(kept, c)
	}
	if dropped == 0 || len(kept) == 0 {
		return children
	}
	return kept
}

func translateOr(n *OrNode, tc *translateCtx, negated bool) (query.Query, error) {
	var children []query.Query
	for _, c := range n.Children {
		q, err := translateNode(c, tc, negated)
		if err != nil {
			return nil, err
		}
		if q != nil {
			children = append(children, q)
		}
	}
	if len(children) == 0 {
		return nil, nil
	}
	if len(children) == 1 {
		return children[0], nil
	}
	return bleve.NewDisjunctionQuery(children...), nil
}

func translateNot(n *NotNode, tc *translateCtx, negated bool) (query.Query, error) {
	// Flip the negation flag going into the child. When the child is
	// a FieldNode on a per-user field, we record Negated on the
	// PerUserFilter so Go post-filter can invert. When the child is
	// indexable, we wrap in a BooleanQuery{MustNot}.
	inner, err := translateNode(n.Child, tc, !negated)
	if err != nil {
		return nil, err
	}
	if inner == nil {
		return nil, nil
	}
	b := bleve.NewBooleanQuery()
	b.AddMustNot(inner)
	// Bleve BooleanQuery requires at least one must/should to return
	// any results; pair with a match-all so "NOT something" returns
	// all docs that aren't `something`.
	b.AddMust(bleve.NewMatchAllQuery())
	return b, nil
}

func translateField(n *FieldNode, tc *translateCtx, negated bool) (query.Query, error) {
	// Per-user fields → post-filter, not Bleve.
	if _, ok := perUserFieldSet[n.Field]; ok {
		// A malformed date (last_played:>30d, no sign) must be refused here, like
		// the indexed date fields are. Left to the matcher it matches nothing,
		// and negated it would match every book.
		if IsDateField(n.Field) {
			if err := CheckDateNode(n, tc.now); err != nil {
				return nil, err
			}
		}
		if tc.leaf != nil {
			return tc.leaf(PerUserFilter{Node: n}), nil
		}
		tc.perUser = append(tc.perUser, PerUserFilter{Node: n, Negated: negated})
		return nil, nil
	}

	// tag: is an exact filter the caller applies (SplitTagTerms); the index cannot
	// answer it exactly, so a term that reaches here was never split off.
	if n.Field == TagField {
		return nil, errTagUnsplit
	}

	// duration: human units (20m, 1h30m; bare = seconds) onto the indexed
	// duration_seconds field. Before 2026-09-27 "duration" went to Bleve as-is,
	// named no indexed field, and every comparison answered 0.
	if target, ok := fieldAliases[n.Field]; ok && n.Field == "duration" {
		return translateDuration(n, target)
	}
	if n.Field == "duration_seconds" {
		return translateDuration(n, n.Field)
	}

	// Date fields (date_added, date_modified and their aliases): absolute or
	// relative terms onto the indexed datetime fields.
	if target, ok := indexedDateField(n.Field); ok {
		return translateDate(n, target, tc.now)
	}

	// Range queries.
	if n.Op == "range" {
		return buildNumericRange(n.Field, n.RangeMin, n.RangeMax, true, true)
	}

	// Comparator queries (>, <, >=, <=).
	if n.Op == ">" || n.Op == "<" || n.Op == ">=" || n.Op == "<=" {
		minInclusive := n.Op == ">="
		maxInclusive := n.Op == "<="
		switch n.Op {
		case ">", ">=":
			return buildNumericRange(n.Field, n.Value, "", minInclusive, true)
		case "<", "<=":
			return buildNumericRange(n.Field, "", n.Value, true, maxInclusive)
		}
	}

	// Fuzzy / prefix / wildcard — take precedence over default match.
	if (n.Fuzzy || n.Prefix || n.Wildcard) && strings.Contains(n.Value, "_") {
		pattern := n.Value
		if n.Wildcard {
			if n.Prefix {
				pattern = "*" + pattern + "*"
			} else {
				pattern = "*" + pattern
			}
		}
		return underscorePatternQuery(n.Field, pattern, n.Prefix && !n.Wildcard, n.Fuzzy, n.Boost), nil
	}
	if n.Fuzzy {
		// FuzzyQuery bypasses the field analyser exactly as PrefixQuery and
		// WildcardQuery do (see patternTerm), so an uppercase term could never
		// come within edit distance of the lowercased stored terms.
		fq := bleve.NewFuzzyQuery(patternTerm(n.Value))
		fq.SetField(n.Field)
		if n.Boost > 0 {
			fq.SetBoost(n.Boost)
		}
		return fq, nil
	}
	if n.Prefix && !n.Wildcard {
		if words := indexWords(n.Value); len(words) > 0 && !isOneWord(words, n.Value) {
			return wordsThenPrefix(n.Field, words, n.Boost), nil
		}
		pq := bleve.NewPrefixQuery(patternTerm(n.Value))
		pq.SetField(n.Field)
		if n.Boost > 0 {
			pq.SetBoost(n.Boost)
		}
		return pq, nil
	}
	if n.Wildcard {
		pattern := patternTerm(n.Value)
		if n.Prefix {
			pattern = "*" + pattern + "*"
		} else {
			pattern = "*" + pattern
		}
		wq := bleve.NewWildcardQuery(pattern)
		wq.SetField(n.Field)
		if n.Boost > 0 {
			wq.SetBoost(n.Boost)
		}
		return wq, nil
	}

	// Default: phrase match if quoted, otherwise regular match.
	if n.Quoted {
		pq := bleve.NewMatchPhraseQuery(n.Value)
		pq.SetField(n.Field)
		if n.Boost > 0 {
			pq.SetBoost(n.Boost)
		}
		return pq, nil
	}
	mq := bleve.NewMatchQuery(n.Value)
	mq.SetField(n.Field)
	if n.Boost > 0 {
		mq.SetBoost(n.Boost)
	}
	return mq, nil
}

// indexedDateField maps a query field to the indexed datetime field it names.
// last_played is not here: it is per-user and never reaches this path.
func indexedDateField(field string) (string, bool) {
	switch field {
	case "date_added", "added":
		return "date_added", true
	case "date_modified", "modified":
		return "date_modified", true
	}
	return "", false
}

// translateDate builds a datetime range on an indexed date field from a date
// term. Terms are absolute (RFC 3339, YYYY-MM-DD) or relative to now (see
// ParseDateTerm). Equality on a bare YYYY-MM-DD matches that whole UTC day; on
// any other term it is the one-instant range.
func translateDate(n *FieldNode, field string, now time.Time) (query.Query, error) {
	iv, err := dateTermInterval(n, now)
	if err != nil {
		return nil, err
	}
	inc, exc := true, false
	var lo, hi time.Time
	if iv.hasLo {
		lo = iv.lo
	}
	if iv.hasHi {
		hi = iv.hi
	}
	q := bleve.NewDateRangeInclusiveQuery(lo, hi, &inc, &exc)
	q.SetField(field)
	return q, nil
}

// translateDuration builds a numeric range on the indexed seconds field from
// a duration term. Equality (duration:20m) is the one-point range.
func translateDuration(n *FieldNode, field string) (query.Query, error) {
	if n.Op == "range" {
		lo, err := durationBound(n.RangeMin)
		if err != nil {
			return nil, err
		}
		hi, err := durationBound(n.RangeMax)
		if err != nil {
			return nil, err
		}
		return buildNumericRange(field, lo, hi, true, true)
	}
	v, err := durationBound(n.Value)
	if err != nil {
		return nil, err
	}
	if v == "" {
		return nil, fmt.Errorf("duration: empty value")
	}
	switch n.Op {
	case ">":
		return buildNumericRange(field, v, "", false, true)
	case ">=":
		return buildNumericRange(field, v, "", true, true)
	case "<":
		return buildNumericRange(field, "", v, true, false)
	case "<=":
		return buildNumericRange(field, "", v, true, true)
	default:
		return buildNumericRange(field, v, v, true, true)
	}
}

func translateValueAlt(n *ValueAltNode, tc *translateCtx, negated bool) (query.Query, error) {
	// Per-user field alternation still goes to post-filter. Rare in
	// practice but handle it for correctness.
	if _, ok := perUserFieldSet[n.Field]; ok {
		// ONE filter holding every alternative, so the matcher can OR them. Each
		// alternative used to be its own filter, and filters are ANDed: a book
		// cannot be both finished and in_progress, so read_status:(a|b) matched
		// nothing, and the date alternation disagreed with date_added's OR.
		// Negation applies to the whole group: -f:(a|b) is "none of them", which
		// is what ANDing the negated alternatives meant, so it is unchanged.
		if IsDateField(n.Field) {
			for _, v := range n.Values {
				if err := CheckDateNode(&FieldNode{Field: n.Field, Value: v}, tc.now); err != nil {
					return nil, err
				}
			}
		}
		if tc.leaf != nil {
			if f, ok := perUserAltFilter(n, false); ok {
				return tc.leaf(f), nil
			}
			return nil, nil
		}
		if f, ok := perUserAltFilter(n, negated); ok {
			tc.perUser = append(tc.perUser, f)
		}
		return nil, nil
	}

	// date_added:(2026-03-31|-30d): each alternative is a date term on the
	// indexed field, refused when malformed. Matching it as text would silently
	// find nothing.
	if target, ok := indexedDateField(n.Field); ok {
		var dates []query.Query
		for _, v := range n.Values {
			dq, err := translateDate(&FieldNode{Field: n.Field, Value: v}, target, tc.now)
			if err != nil {
				return nil, err
			}
			dates = append(dates, dq)
		}
		if len(dates) == 0 {
			return nil, nil
		}
		if len(dates) == 1 {
			return dates[0], nil
		}
		return bleve.NewDisjunctionQuery(dates...), nil
	}

	if n.Field == TagField {
		return nil, errTagUnsplit
	}
	var children []query.Query
	for _, v := range n.Values {
		mq := bleve.NewMatchQuery(v)
		mq.SetField(n.Field)
		children = append(children, mq)
	}
	if len(children) == 0 {
		return nil, nil
	}
	if len(children) == 1 {
		return children[0], nil
	}
	return bleve.NewDisjunctionQuery(children...), nil
}

// patternTerm normalises a term destined for a PrefixQuery or WildcardQuery.
//
// Those two query types match against the index's stored terms WITHOUT running
// the field analyser over the input, unlike MatchQuery. The text fields are
// indexed with the English analyser, whose first step lowercases, so a term
// carrying any uppercase can never equal a stored term and the query silently
// returns zero hits. Measured on production 2026-08-13: "Hyperion*" -> 0 while
// "hyperion*" -> 21, "Dragon*" -> 0 while "dragon*" -> 1757. The web UI appends
// '*' to what the user typed, so this fired on ordinary capitalised typing.
//
// Lowercasing is the only analyser step that can be reproduced here: stemming
// a prefix would change which terms it is allowed to reach ("classe" must
// still match "classes"), so it is deliberately not applied.
func patternTerm(s string) string { return strings.ToLower(s) }

// underscorePatternQuery handles a prefix, fuzzy or wildcard term that
// contains '_'. Those query types bypass the field analyser (see
// patternTerm), so the index's underscore char filter never runs on them: the
// index holds "arcane" and "chef" as separate terms, and a prefix query for
// "arcane_ch" can match neither. Split the term the way the char filter does
// and AND the parts: every part but the last is a whole word (analysed
// match), the last keeps the prefix; a part carrying '*' or '?' stays a
// wildcard; a fuzzy term makes every part fuzzy.
func underscorePatternQuery(field, pattern string, lastIsPrefix, fuzzy bool, boost float64) query.Query {
	parts := strings.FieldsFunc(pattern, func(r rune) bool { return r == '_' })
	children := make([]query.Query, 0, len(parts))
	for i, part := range parts {
		last := i == len(parts)-1
		var q query.Query
		switch {
		case fuzzy:
			fq := bleve.NewFuzzyQuery(patternTerm(part))
			fq.SetField(field)
			q = fq
		case strings.ContainsAny(part, "*?"):
			wq := bleve.NewWildcardQuery(patternTerm(part))
			wq.SetField(field)
			q = wq
		case last && lastIsPrefix:
			pq := bleve.NewPrefixQuery(patternTerm(part))
			pq.SetField(field)
			q = pq
		default:
			mq := bleve.NewMatchQuery(part)
			mq.SetField(field)
			q = mq
		}
		children = append(children, q)
	}
	if len(children) == 1 {
		if b, ok := children[0].(query.BoostableQuery); ok && boost > 0 {
			b.SetBoost(boost)
		}
		return children[0]
	}
	cq := bleve.NewConjunctionQuery(children...)
	if boost > 0 {
		cq.SetBoost(boost)
	}
	return cq
}

func translateFreeText(n *FreeTextNode) query.Query {
	if (n.Prefix || n.Fuzzy) && strings.Contains(n.Value, "_") {
		return underscorePatternQuery("", n.Value, n.Prefix, n.Fuzzy, 0)
	}
	if n.Prefix {
		if words := indexWords(n.Value); len(words) > 0 && !isOneWord(words, n.Value) {
			return wordsThenPrefix("", words, 0)
		}
		return bleve.NewPrefixQuery(patternTerm(n.Value))
	}
	if n.Fuzzy {
		// Same analyser bypass as the fielded branch above; the 2026-08-13
		// fragment named one call site — there are two.
		return bleve.NewFuzzyQuery(patternTerm(n.Value))
	}
	spellings := apostropheSpellings(n.Value)
	if n.Quoted {
		if len(spellings) == 1 {
			return bleve.NewMatchPhraseQuery(n.Value)
		}
		phrases := make([]query.Query, 0, len(spellings))
		for _, v := range spellings {
			phrases = append(phrases, bleve.NewMatchPhraseQuery(v))
		}
		return bleve.NewDisjunctionQuery(phrases...)
	}
	children := make([]query.Query, 0, len(spellings)*(len(textFieldBoosts)+1))
	for _, v := range spellings {
		for _, fb := range textFieldBoosts {
			mq := bleve.NewMatchQuery(v)
			mq.SetField(fb.Field)
			mq.SetBoost(fb.Boost)
			children = append(children, mq)
		}
		// Unfielded child preserves recall: anything that matched via _all
		// before (tags, genre, isbn text) still matches, at neutral weight.
		children = append(children, bleve.NewMatchQuery(v))
	}
	return bleve.NewDisjunctionQuery(children...)
}

// apostropheSpellings lists the ways to write s with a straight or a curly
// apostrophe, s first. The index keeps an apostrophe inside a word (can't and
// can’t are different terms), titles come with either, and a phone keyboard
// types the curly one, so a search asks for both. Text without one is itself.
func apostropheSpellings(s string) []string {
	out := []string{s}
	straight := strings.NewReplacer("‘", "'", "’", "'").Replace(s)
	for _, v := range []string{straight, strings.ReplaceAll(straight, "'", "’")} {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// wordTokenizer is the tokenizer the index's text analyzers cut fields with. nil
// if the registry lookup fails; callers then keep the term as typed.
var wordTokenizer = func() analysis.Tokenizer {
	t, err := registry.NewCache().TokenizerNamed(unicodetok.Name)
	if err != nil {
		return nil
	}
	return t
}()

// indexWords cuts a prefix term into the words the index would have cut it into.
// A prefix query is not analysed, so "catch-22*" asked for a stored term
// "catch-22" where the index holds "catch" and "22", and found nothing. A
// possessive ending is dropped as the English analyzer drops it.
func indexWords(s string) []string {
	if wordTokenizer == nil {
		return []string{s}
	}
	var words []string
	for _, tok := range wordTokenizer.Tokenize([]byte(s)) {
		w := string(tok.Term)
		for _, suffix := range []string{"'s", "’s", "'S", "’S"} {
			w = strings.TrimSuffix(w, suffix)
		}
		if w != "" {
			words = append(words, w)
		}
	}
	return words
}

func isOneWord(words []string, typed string) bool {
	return len(words) == 1 && words[0] == typed && len(apostropheSpellings(typed)) == 1
}

// wordsThenPrefix matches every word but the last whole and the last as a prefix.
func wordsThenPrefix(field string, words []string, boost float64) query.Query {
	children := make([]query.Query, 0, len(words))
	for i, w := range words {
		var spelled []query.Query
		for _, v := range apostropheSpellings(w) {
			if i < len(words)-1 {
				mq := bleve.NewMatchQuery(v)
				mq.SetField(field)
				mq.SetBoost(max(boost, 1))
				spelled = append(spelled, mq)
				continue
			}
			pq := bleve.NewPrefixQuery(patternTerm(v))
			pq.SetField(field)
			pq.SetBoost(max(boost, 1))
			spelled = append(spelled, pq)
		}
		if len(spelled) == 1 {
			children = append(children, spelled[0])
		} else {
			children = append(children, bleve.NewDisjunctionQuery(spelled...))
		}
	}
	if len(children) == 1 {
		return children[0]
	}
	return bleve.NewConjunctionQuery(children...)
}

// buildNumericRange constructs a NumericRangeQuery for the given
// bounds. Empty-string bounds are treated as unbounded on that side.
func buildNumericRange(field, minS, maxS string, minInclusive, maxInclusive bool) (query.Query, error) {
	var minPtr, maxPtr *float64
	if minS != "" {
		v, err := strconv.ParseFloat(minS, 64)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid numeric bound %q: %w", field, minS, err)
		}
		minPtr = &v
	}
	if maxS != "" {
		v, err := strconv.ParseFloat(maxS, 64)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid numeric bound %q: %w", field, maxS, err)
		}
		maxPtr = &v
	}
	minInc := minInclusive
	maxInc := maxInclusive
	nrq := bleve.NewNumericRangeInclusiveQuery(minPtr, maxPtr, &minInc, &maxInc)
	nrq.SetField(field)
	return nrq, nil
}

// perUserAltFilter is the filter for a per-user alternation: one term when it
// lists a single value, one filter holding every alternative otherwise, and no
// filter (ok false) when it lists none. The translator (a query string) and
// PerUserFilterForTerm (the Library list's filters=) both build it here, so the
// two entry points cannot disagree on what read_status:(a|b) means.
func perUserAltFilter(n *ValueAltNode, negated bool) (PerUserFilter, bool) {
	alts := make([]*FieldNode, 0, len(n.Values))
	for _, v := range n.Values {
		alts = append(alts, &FieldNode{Field: n.Field, Value: v})
	}
	switch len(alts) {
	case 0:
		return PerUserFilter{}, false
	case 1:
		return PerUserFilter{Node: alts[0], Negated: negated}, true
	default:
		return PerUserFilter{Alternatives: alts, Negated: negated}, true
	}
}

// textFieldBoosts is the query-time boost table for free-text search. The
// index has no per-field weight (books' searchindex.Fields declares none), so
// translateFreeText fans a free-text term out across these fields with these
// weights, and searchindex.Translate carries each weight onto its node. Keep
// in sync with books' analysed free-text fields (searchindex.Fields).
var textFieldBoosts = []struct {
	Field string
	Boost float64
}{
	{"title", 3.0}, {"author", 2.0}, {"series", 1.5}, {"narrator", 1.2},
	{"publisher", 1.0}, {"description", 0.5}, {"file_path", 0.5},
}
