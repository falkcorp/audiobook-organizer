// file: internal/personname/no_answer.go
// guid: 42b858a4-d1e0-4b84-abec-12ae5625733a

package personname

import (
	"regexp"
	"strings"
)

// noAnswerRe is a phrase that says a value is missing: "not specified", "N/A",
// "Not found in filename", "unknown narrator".
var noAnswerRe = regexp.MustCompile(`(?i)^(?:not (?:specified|available|found|provided|given|listed|mentioned|applicable|stated|identified|indicated|included)(?: (?:in|from) (?:the )?(?:file ?name|title|path))?|unspecified|n/a|unknown (?:author|narrator|publisher|series|title)|no (?:author|narrator|publisher|series|title)|(?:author|narrator|publisher|series|title)(?: name)? (?:unknown|unspecified|not (?:specified|available|found|provided|given|listed|mentioned))(?: (?:in|from) (?:the )?(?:file ?name|title|path))?)$`)

// noAnswerWords are the single words that mean the same. A book can carry one
// as its title.
var noAnswerWords = map[string]bool{
	"unknown": true, "none": true, "null": true, "nil": true, "undefined": true, "na": true, "tbd": true,
}

func trimNoAnswer(s string) string {
	return strings.Trim(strings.Join(strings.Fields(s), " "), `.-"'()[]<> `)
}

// IsNoAnswerPhrase reports a phrase that says a value is missing, whatever the
// field. The empty string is none.
func IsNoAnswerPhrase(s string) bool {
	return noAnswerRe.MatchString(trimNoAnswer(s))
}

// IsNoAnswer is IsNoAnswerPhrase, and also a single word such as "unknown" or
// "none". It is for people, publishers and series; ask IsNoAnswerPhrase about a
// title.
func IsNoAnswer(s string) bool {
	return IsNoAnswerPhrase(s) || noAnswerWords[strings.ToLower(trimNoAnswer(s))]
}
