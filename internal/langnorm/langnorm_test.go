// file: internal/langnorm/langnorm_test.go
// guid: 55578f1d-8839-45b9-955a-3c24d607f832

package langnorm

import "testing"

func TestName(t *testing.T) {
	cases := map[string]string{
		"english": "English", "English": "English", "en": "English", "eng": "English", " ENG ": "English",
		"en-US": "English", "en_GB": "English", "deu": "German", "ger": "German", "fra": "French",
		"XXX": "", "und": "", "": "", "  ": "", "unknown": "",
		"Klingon": "Klingon", " Esperanto ": "Esperanto", "Yen Audio": "Yen Audio",
	}
	for in, want := range cases {
		if got := Name(in); got != want {
			t.Errorf("Name(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCode(t *testing.T) {
	cases := map[string]string{
		"english": "en", "ENG": "en", "en-us": "en", "German": "de", "zho": "zh",
		"XXX": "", "": "", "Klingon": "klingon",
	}
	for in, want := range cases {
		if got := Code(in); got != want {
			t.Errorf("Code(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizePtr(t *testing.T) {
	if NormalizePtr(nil) != nil {
		t.Fatal("nil in, nil out")
	}
	x := "XXX"
	if NormalizePtr(&x) != nil {
		t.Fatal("placeholder must clear")
	}
	e := "english"
	if got := NormalizePtr(&e); got == nil || *got != "English" {
		t.Fatalf("got %v", got)
	}
	same := "English"
	if got := NormalizePtr(&same); got != &same {
		t.Fatal("an already-canonical value keeps its pointer")
	}
}
