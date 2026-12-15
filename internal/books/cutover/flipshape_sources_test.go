// file: internal/books/cutover/flipshape_sources_test.go
// guid: 406a2148-cbac-48f9-9651-644d157a8d13

package cutover

import (
	"slices"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m3"
	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m4"
	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m5"
	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m6"
	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
)

// TestShapeMatchesCutoverSources holds flipshape's frozen key spaces equal to
// the steps that computed them, for as long as those steps exist: R3 deletes
// them and keeps only flipshape's literals.
func TestShapeMatchesCutoverSources(t *testing.T) {
	var drained []string
	for _, n := range headSecretRows() {
		drained = append(drained, string(settingKey(n)))
	}
	for _, c := range []struct {
		name      string
		got, want []string
	}{
		{"DrainedSecretKeys", flipshape.DrainedSecretKeys, drained},
		{"IdentitySourceKeys", flipshape.IdentitySourceKeys, m3.SourceKeys()},
		{"TasksSourcePrefixes", flipshape.TasksSourcePrefixes, m4.SourcePrefixes()},
		{"TasksSourceKeys", flipshape.TasksSourceKeys, m4.SourceKeys()},
		{"LogSourcePrefix", []string{flipshape.LogSourcePrefix}, []string{m5.Prefix}},
		{"IntegrationsRetiredPrefixes", flipshape.IntegrationsRetiredPrefixes,
			[]string{m6.PrefixAIJob, m6.PrefixAIJobBatch, m6.PrefixAIJobPayload, m6.PrefixImportPath, m6.PrefixDailyBudget, m6.PrefixThrottle}},
		{"M6 keys", []string{flipshape.KeyImportCounter, flipshape.PrefixDirty, flipshape.PrefixRootScan},
			[]string{m6.KeyImportCounter, m6.PrefixDirty, m6.PrefixRootScan}},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s = %q, the cutover computes %q", c.name, c.got, c.want)
		}
	}
}
