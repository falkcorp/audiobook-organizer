// file: internal/books/shaped_support_test.go
// version: 0.1.0
// guid: fcd69426-6832-4c1c-80ea-f34a94ab7092
// last-edited: 2026-11-22

package books

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The two helpers production_shaped_test.go calls and the deleted cutover suite
// (cutover_suite_test.go) used to define. They live in their own file so that
// production_shaped_test.go stays as it was: the R2-shaped scale generator
// (R3-shaped-r2) replaces that test and deletes this file with it.

// corpusBuilderDir is the directory the corpus' builder ran in (a scratch
// checkout of stage 1): the stored path settings name it.
const corpusBuilderDir = "/tmp/r2corpus/stage1"

// repointCorpusPaths rewrites the stored config blob's builder-relative paths
// to the copy at work, so the boot validates directories that exist (the
// builder's scratch directory is gone by then). A store whose blob names no
// builder path is left alone.
func repointCorpusPaths(t *testing.T, work string) {
	t.Helper()
	st, err := database.OpenStandalone(r2StoreDB(work), database.StandaloneOptions{})
	require.NoError(t, err)
	defer func() { require.NoError(t, st.Close()) }()
	s, err := st.GetSetting("config_blob")
	require.NoError(t, err)
	if s == nil || !strings.Contains(s.Value, corpusBuilderDir) {
		return
	}
	require.NoError(t, st.SetSetting("config_blob", strings.ReplaceAll(s.Value, corpusBuilderDir, work), s.Type, false))
}
