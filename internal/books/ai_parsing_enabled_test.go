// file: internal/books/ai_parsing_enabled_test.go
// guid: ffc7795d-10b2-4455-8898-96185c23940a

package books

import (
	"encoding/json"
	"testing"

	coreconfig "github.com/falkcorp/mediacore/config"
)

// TestAIParsingEnabled: the layer's gate reads modules.books.ai.enable_ai_parsing
// through Deps.Config at each call, with HEAD's default (true) when there is no
// config boot or the key is unregistered, and closed for a value that does not
// decode.
func TestAIParsingEnabled(t *testing.T) {
	key := func(effective string) keyReads {
		return keyReads{path: gateEnableAIParsing, ok: true, ks: coreconfig.KeyState{Effective: json.RawMessage(effective)}}
	}
	cases := []struct {
		name string
		acc  keyReads
		nil_ bool
		want bool
	}{
		{name: "no config boot", nil_: true, want: true},
		{name: "unregistered", acc: keyReads{path: "modules.books.other"}, want: true},
		{name: "on", acc: key("true"), want: true},
		{name: "off", acc: key("false"), want: false},
		{name: "not a boolean", acc: key(`"yes"`), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gate := aiParsingEnabled(tc.acc)
			if tc.nil_ {
				gate = aiParsingEnabled(nil)
			}
			if got := gate(); got != tc.want {
				t.Fatalf("aiParsingEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}
