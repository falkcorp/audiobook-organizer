// file: internal/config/scan_roots_test.go
// guid: 2c94d7e0-81b5-4f36-a0c2-6e1f93b7d405

package config

import (
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"reflect"
	"sort"
	"testing"
)

func TestConfigConfiguredScanRoots(t *testing.T) {
	libroot.SetForTest(t, "")
	var c Config
	if got := c.ConfiguredScanRoots(); len(got) != 0 {
		t.Fatalf("empty config: %v", got)
	}
	libroot.SetForTest(t, "/lib/audiobooks")
	c.ITunes.MediaRoot = "/it/Media"
	c.ITunes.LibraryITLPath = "/it/ao/iTunes Library.itl"
	c.ITunes.Libraries.Original.XMLPath = "/it/orig/iTunes Music Library.xml"
	got := c.ConfiguredScanRoots()
	sort.Strings(got)
	want := []string{"/it/Media", "/it/ao", "/it/orig", "/lib/audiobooks"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
