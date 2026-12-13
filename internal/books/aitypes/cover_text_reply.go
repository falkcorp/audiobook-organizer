// file: internal/books/aitypes/cover_text_reply.go
// guid: 1c19c88d-559d-459d-aba5-0ea23b75b03c

package aitypes

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/covertext"
)

// stripJSONFence removes a surrounding Markdown code fence (```json ... ```)
// and any prose before the first "{" or after the last "}".
func stripJSONFence(s string) string {
	s = strings.TrimSpace(s)
	if after, ok := strings.CutPrefix(s, "```"); ok {
		s = after
		if nl := strings.IndexByte(s, '\n'); nl >= 0 && !strings.Contains(s[:nl], "{") {
			s = s[nl+1:] // drop the info string ("json")
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
	}
	if i, j := strings.IndexByte(s, '{'), strings.LastIndexByte(s, '}'); i >= 0 && j > i {
		s = s[i : j+1]
	}
	return strings.TrimSpace(s)
}

// coverTextReply is the wire form. Lists and the series number are decoded
// leniently: a model may send one string where a list is asked for, or a
// number for series_number.
type coverTextReply struct {
	Title        string          `json:"title"`
	Subtitle     string          `json:"subtitle"`
	Authors      json.RawMessage `json:"authors"`
	Author       json.RawMessage `json:"author"`
	Narrators    json.RawMessage `json:"narrators"`
	Narrator     json.RawMessage `json:"narrator"`
	Series       string          `json:"series"`
	SeriesNumber json.RawMessage `json:"series_number"`
	Publisher    string          `json:"publisher"`
	OtherText    json.RawMessage `json:"other_text"`
}

func lenientStrings(raws ...json.RawMessage) ([]string, error) {
	var out []string
	for _, raw := range raws {
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var list []string
		if err := json.Unmarshal(raw, &list); err == nil {
			out = append(out, list...)
			continue
		}
		var one string
		if err := json.Unmarshal(raw, &one); err != nil {
			return nil, err
		}
		out = append(out, one)
	}
	var clean []string
	for _, s := range out {
		if s = strings.TrimSpace(s); s != "" {
			clean = append(clean, s)
		}
	}
	return clean, nil
}

func lenientScalar(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s), nil
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return "", err
	}
	return strconv.FormatFloat(f, 'f', -1, 64), nil
}

// ParseCoverTextReply parses the model's reply into covertext.Text. An empty
// object is a valid "nothing legible" read; anything that is not a JSON
// object after fence stripping is an error carrying a sanitized excerpt.
func ParseCoverTextReply(content string) (*covertext.Text, error) {
	body := stripJSONFence(content)
	var w coverTextReply
	if err := json.Unmarshal([]byte(body), &w); err != nil {
		// Covers often carry quoted review blurbs, and the vision model copies
		// their quote marks into the JSON unescaped. Retry once with those
		// escaped before giving up.
		if rerr := json.Unmarshal([]byte(escapeStrayQuotes(body)), &w); rerr == nil {
			err = nil
		}
		if err != nil {
			return nil, newReplyParseError(fmt.Errorf("cover text reply is not a JSON object: %w", err), content)
		}
	}
	authors, err := lenientStrings(w.Authors, w.Author)
	if err != nil {
		return nil, newReplyParseError(fmt.Errorf("cover text authors: %w", err), content)
	}
	narrators, err := lenientStrings(w.Narrators, w.Narrator)
	if err != nil {
		return nil, newReplyParseError(fmt.Errorf("cover text narrators: %w", err), content)
	}
	other, err := lenientStrings(w.OtherText)
	if err != nil {
		return nil, newReplyParseError(fmt.Errorf("cover text other_text: %w", err), content)
	}
	num, err := lenientScalar(w.SeriesNumber)
	if err != nil {
		return nil, newReplyParseError(fmt.Errorf("cover text series_number: %w", err), content)
	}
	return &covertext.Text{
		Title:        strings.TrimSpace(w.Title),
		Subtitle:     strings.TrimSpace(w.Subtitle),
		Authors:      authors,
		Narrators:    narrators,
		Series:       strings.TrimSpace(w.Series),
		SeriesNumber: num,
		Publisher:    strings.TrimSpace(w.Publisher),
		OtherText:    other,
	}, nil
}

// escapeStrayQuotes escapes double quotes that sit inside a JSON string but
// cannot be its closing quote: a quote closes the string only when the next
// non-space character is one of , : ] } or the end of input. Any other quote
// is treated as literal text, as in ["\"GREAT BOOK!\" -Reviewer"] written
// by the model as [""GREAT BOOK!" -Reviewer"]. Valid JSON is returned
// unchanged, because in valid JSON every closing quote is followed by one of
// those characters.
func escapeStrayQuotes(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	inString := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			b.WriteByte(c)
			continue
		}
		switch c {
		case '\\':
			b.WriteByte(c)
			if i+1 < len(s) {
				i++
				b.WriteByte(s[i])
			}
		case '"':
			j := i + 1
			for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
				j++
			}
			if j == len(s) || strings.IndexByte(",:]}", s[j]) >= 0 {
				inString = false
				b.WriteByte(c)
			} else {
				b.WriteString(`\"`)
			}
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}
