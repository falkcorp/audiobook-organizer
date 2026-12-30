// file: internal/arch/classi_gone_test.go
// guid: efcfabec-c019-459f-9717-71093d5f4f8d

package arch

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/configkeys"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// The class-i settings (the rename table's ClassInput rows: root_dir,
// path_aliases, protected_paths, the path mappings, metadata_sources,
// ai_endpoints, openai_base_url, deluge_web_url, download_client and plugins)
// left config.Config at the F7-09 flip (ruling R17): each one is read from its
// native store (core.library.*, an integrations instance) through the reader
// books installs, and the Facade's residual branch that kept them in the
// settings blob is deleted. These guards keep both from coming back.

// configJSONPaths is every json path of t's fields, dotted ("itunes.path_mappings").
func configJSONPaths(t reflect.Type, prefix string, out map[string]bool) {
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		out[path] = true
		if ft := f.Type; ft.Kind() == reflect.Struct {
			configJSONPaths(ft, path, out)
		}
	}
}

// TestClassInputFieldsAreNotConfigFields fails while config.Config (or a struct
// under it) has a field whose json path is a ClassInput row's head.
func TestClassInputFieldsAreNotConfigFields(t *testing.T) {
	paths := map[string]bool{}
	configJSONPaths(reflect.TypeFor[config.Config](), "", paths)
	var back, heads []string
	for _, r := range configkeys.Table().Rows {
		if r.Class != configkeys.ClassInput {
			continue
		}
		heads = append(heads, r.Head)
		if paths[r.Head] {
			back = append(back, r.Head)
		}
	}
	if len(heads) == 0 {
		t.Fatal("the rename table has no ClassInput row: the guard checks nothing")
	}
	slices.Sort(back)
	if len(back) > 0 {
		t.Fatalf("class-i settings are config.Config fields again (F7-09 R17: read them from core.library.* or the integrations instance through the installed reader):\n  %s",
			strings.Join(back, "\n  "))
	}
}

// residualNames are the identifiers of the residual branch: the Facade's
// blob-backed class-i keys and the view class that marked them.
var residualNames = regexp.MustCompile(`\b(KeyClassInput|WithResidual|configResidual|ResidualStore)\b|appconfig\.Residual\b|type Residual\b`)

// TestResidualBranchIsGone fails while a production file names the residual
// branch the flip deleted.
func TestResidualBranchIsGone(t *testing.T) {
	var found []string
	for path, src := range productionGoFiles(t) {
		if !spells(src, "KeyClassInput", "Residual") { // every alternative of residualNames holds one
			continue
		}
		for _, line := range strings.Split(string(src), "\n") {
			if l := strings.TrimSpace(line); strings.HasPrefix(l, "//") {
				continue
			}
			if m := residualNames.FindString(line); m != "" {
				found = append(found, path+": "+m)
			}
		}
	}
	slices.Sort(found)
	if len(found) > 0 {
		t.Fatalf("the Facade's residual branch is back (F7-09 stage 3 deleted it):\n  %s", strings.Join(found, "\n  "))
	}
}
