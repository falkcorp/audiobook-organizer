// file: internal/search/per_user_match.go
// guid: a82911d7-d9dc-4f47-9863-1a7638e47194

// Per-user DSL filter evaluation (INIT-4 T2). Moved here — verbatim —
// from internal/playlist/evaluator.go so internal/search is the single
// exported source of truth for matching a database.UserBookState
// against the PerUserFilter slice TranslateAt peels off the DSL AST.
// Both the playlist evaluator and searchWithBleve delegate to
// MatchPerUserFilters instead of each carrying their own copy.

package search

import (
	"strconv"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// MatchPerUserFilters reports whether state satisfies EVERY filter
// (AND semantics; Negated inverts per filter). A filter with Alternatives holds
// when ANY alternative matches (OR within the group, AND across groups); negated,
// it holds when none does. state==nil is evaluated
// as the zero-value UserBookState — read_status:finished rejects an
// unstarted book, negated filters can still succeed.
//
// now is the instant relative date terms (last_played:>-30d) resolve against.
// The caller takes it ONCE per evaluation and passes the same value for every
// row, so a window cannot move between the first book and the last one; the
// clock is not read here. A caller with no relative terms still passes it.
func MatchPerUserFilters(state *database.UserBookState, filters []PerUserFilter, now time.Time) bool {
	for _, f := range filters {
		var ok bool
		if len(f.Alternatives) > 0 {
			for _, alt := range f.Alternatives {
				if perUserFilterMatches(state, alt, now) {
					ok = true
					break
				}
			}
		} else {
			ok = perUserFilterMatches(state, f.Node, now)
		}
		if f.Negated {
			ok = !ok
		}
		if !ok {
			return false
		}
	}
	return true
}

// perUserFilterMatches evaluates a single FieldNode against a
// UserBookState. A nil state means the user has no record — only
// negated filters can succeed against nil.
func perUserFilterMatches(state *database.UserBookState, node *FieldNode, now time.Time) bool {
	if state == nil {
		// Treat absence as a zero-value state: status="" + progress=0.
		state = &database.UserBookState{}
	}
	switch node.Field {
	case "read_status":
		// A book the user has no row for, or whose row carries no status yet,
		// has not been started: it is "unstarted", the same word the status
		// machine writes for an auto row that has not moved. Comparing the raw
		// empty string meant read_status:unstarted matched only rows that said
		// so and missed every book the user never opened, which is most of the
		// library.
		status := state.Status
		if status == "" {
			status = database.UserBookStatusUnstarted
		}
		return strings.EqualFold(status, node.Value)
	case "progress_pct":
		return numericFieldMatches(float64(state.ProgressPct), node)
	case "user_rating_overall", "user_rating_story", "user_rating_performance":
		// An unrated book has no number to compare: user_rating_overall:<3 is
		// what the viewer rated low, not everything they never rated.
		stars := viewerStars(state.Rating, node.Field)
		return stars != nil && numericFieldMatches(*stars, node)
	case "last_played":
		// last_played:* is "has been played at all"; MatchTimeNode knows the form.
		return MatchTimeNode(state.LastActivityAt, node, now)
	default:
		return false
	}
}

func viewerStars(r *database.UserRating, field string) *float64 {
	if r == nil {
		return nil
	}
	switch field {
	case "user_rating_story":
		return r.Story
	case "user_rating_performance":
		return r.Performance
	}
	return r.Overall
}

func numericFieldMatches(got float64, node *FieldNode) bool {
	switch node.Op {
	case "range":
		lo, err1 := strconv.ParseFloat(node.RangeMin, 64)
		hi, err2 := strconv.ParseFloat(node.RangeMax, 64)
		if err1 != nil || err2 != nil {
			return false
		}
		return got >= lo && got <= hi
	case ">", "<", ">=", "<=", "=", "":
		want, err := strconv.ParseFloat(node.Value, 64)
		if err != nil {
			return false
		}
		switch node.Op {
		case ">":
			return got > want
		case "<":
			return got < want
		case ">=":
			return got >= want
		case "<=":
			return got <= want
		default:
			return got == want
		}
	}
	return false
}

// timeFieldMatches evaluates a date comparison. Terms are absolute (RFC 3339,
// YYYY-MM-DD) or relative to now (see ParseDateTerm); a term that does not parse
// matches nothing here, and is refused earlier by CheckDateNode. What each
// operator means for a bare YYYY-MM-DD is dateTermInterval's rule, shared with
// the Bleve translator.
func timeFieldMatches(got time.Time, node *FieldNode, now time.Time) bool {
	iv, err := dateTermInterval(node, now)
	if err != nil {
		return false
	}
	return iv.contains(got)
}
