// file: internal/books/store/file_tags_test.go
// guid: e4b1289c-d4db-4ee0-a9bb-726b7b3feada

package store

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFileTags_HoldsWhatTheMapHeld(t *testing.T) {
	cases := map[string]map[string]string{
		"nil":         nil,
		"empty map":   {},
		"plain":       {"title": "Year One", "artist": "Alfred Pennyworth", "TRCK": "1/4"},
		"empty name":  {"": "value"},
		"empty value": {"genre": ""},
		"NUL in both": {"a\x00b": "one\x00two", "a": "b"},
		"unicode":     {"títle": "Año Uno – 第一章"},
		"long value":  {"lyrics": strings.Repeat("Gotham ", 5000), "z": "after"},
		"html chars":  {"comment": "<b>Tom & Jerry</b>"},
	}
	for name, m := range cases {
		t.Run(name, func(t *testing.T) {
			tags := NewFileTags(m)
			require.Equal(t, len(m), tags.Len())
			require.Equal(t, len(m) == 0, tags == "", "only the empty set is the zero value")
			got := tags.Map()
			require.Len(t, got, len(m))
			for k, v := range m {
				require.Equal(t, v, got[k])
				one, ok := tags.Get(k)
				require.True(t, ok)
				require.Equal(t, v, one)
			}
			_, ok := tags.Get("not a tag")
			require.False(t, ok)

			// Stored rows and API responses keep the bytes a map gave them.
			type before struct {
				RawTags map[string]string `json:"raw_tags,omitempty"`
			}
			type after struct {
				RawTags FileTags `json:"raw_tags,omitempty"`
			}
			want, err := json.Marshal(before{m})
			require.NoError(t, err)
			have, err := json.Marshal(after{tags})
			require.NoError(t, err)
			require.Equal(t, string(want), string(have))
			var back after
			require.NoError(t, json.Unmarshal(want, &back))
			require.Equal(t, tags, back.RawTags)
		})
	}
}

func TestFileTags_AllIsInNameOrder(t *testing.T) {
	var names []string
	for k := range NewFileTags(map[string]string{"c": "3", "a": "1", "b": "2"}).All() {
		names = append(names, k)
	}
	require.Equal(t, []string{"a", "b", "c"}, names)
}

func TestFileTags_UnmarshalNullAndWrongType(t *testing.T) {
	var tags FileTags
	require.NoError(t, json.Unmarshal([]byte("null"), &tags))
	require.Empty(t, tags)
	require.NoError(t, json.Unmarshal([]byte("{}"), &tags))
	require.Empty(t, tags)
	require.Error(t, json.Unmarshal([]byte(`{"title":7}`), &tags), "a map refused this too")
}

// A value nobody packed must end the walk, not panic or loop.
func TestFileTags_MalformedDataStops(t *testing.T) {
	whole := NewFileTags(map[string]string{"title": "Year One"})
	for _, bad := range []FileTags{"\xff", "\x05ab", "plain text", whole[:len(whole)-1], whole + "\x09x",
		FileTags(strings.Repeat("\xff", 20)), FileTags(strings.Repeat("\xff", 9) + "\x7f")} {
		require.NotPanics(t, func() { _ = bad.Map() }, "%q", bad)
	}
}

// A row stored before the MP4 name fix holds U+FFFD where the © was, and a
// reader can hand over the bare byte: both are kept as ©, and written back so.
func TestFileTags_RepairsDamagedMP4Names(t *testing.T) {
	var stored FileTags
	require.NoError(t, json.Unmarshal([]byte(`{"\ufffdART":"Lucius Fox","\ufffdalb":"Year One","aART":"X"}`), &stored))
	want := map[string]string{"©ART": "Lucius Fox", "©alb": "Year One", "aART": "X"}
	require.Equal(t, want, stored.Map())
	out, err := json.Marshal(stored)
	require.NoError(t, err)
	require.JSONEq(t, `{"©ART":"Lucius Fox","©alb":"Year One","aART":"X"}`, string(out))

	require.Equal(t, want, NewFileTags(map[string]string{"\xa9ART": "Lucius Fox", "\xa9alb": "Year One", "aART": "X"}).Map())
	require.Equal(t, map[string]string{"©ART": "right"},
		NewFileTags(map[string]string{"©ART": "right", "\ufffdART": "damaged", "\xa9ART": "damaged"}).Map())
	require.Equal(t, map[string]string{"a\ufffdb": "kept"}, NewFileTags(map[string]string{"a\ufffdb": "kept"}).Map())
}
