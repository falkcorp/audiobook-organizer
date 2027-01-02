// file: internal/metadata/cleared_tags_test.go
// guid: fa4ef4df-3668-4642-a9ae-ea070d66a3f1

package metadata

import (
	"errors"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/stretchr/testify/require"
)

func TestClearedProperties(t *testing.T) {
	raw := map[string][]string{
		"SERIES": {"Christmas Carol 04"}, "SERIES_INDEX": {"4"}, "GROUPING": {"Christmas Carol 04"},
		"PERFORMER": {"read by narrator"}, "ALBUM": {"A Christmas Carol"},
		"DESCRIPTION": {"A ghost story."}, "COMMENT": {"Ripped from CD"},
	}
	require.Equal(t, []string{"GROUPING", "SERIES", "SERIES_INDEX"}, ClearedProperties(raw, []string{"series"}))
	require.Equal(t, []string{"PERFORMER"}, ClearedProperties(raw, []string{"narrator"}))
	require.Equal(t, []string{"DESCRIPTION"}, ClearedProperties(raw, []string{"description"}), "a comment of the file's own stays")
	require.Nil(t, ClearedProperties(raw, []string{"publisher"}), "a file without the tag is not rewritten")
	require.Nil(t, ClearedProperties(raw, nil))
}

func TestClearedProperties_KeepsAnotherGrouping(t *testing.T) {
	raw := map[string][]string{"SERIES": {"Junk"}, "GROUPING": {"Disc set two"}}
	require.Equal(t, []string{"SERIES"}, ClearedProperties(raw, []string{"series"}))
}

func TestBuildWriteTagMap_Removals(t *testing.T) {
	tags := buildWriteTagMap(map[string]any{"publisher": "Tor", RemovePropertiesKey: []string{"SERIES", "PUBLISHER"}})
	vals, ok := tags["SERIES"]
	require.True(t, ok)
	require.Empty(t, vals)
	require.Equal(t, []string{"Tor"}, tags["PUBLISHER"], "a value to write outranks a removal")
}

// The CLI writers cannot remove a tag, so falling back to one would report a
// removal that never happened.
func TestWriteInPlace_NoCLIFallbackForARemoval(t *testing.T) {
	old := cliTagWriter
	t.Cleanup(func() { cliTagWriter = old })
	calls := 0
	cliTagWriter = func(string, map[string]any, fileops.OperationConfig) error { calls++; return errors.New("cli") }

	old2 := taglibAvailable
	t.Cleanup(func() { taglibAvailable = old2 })
	missing := t.TempDir() + "/missing.m4b"
	_, err := writeMetadataToFileInPlace(missing, map[string]any{RemovePropertiesKey: []string{"SERIES"}}, fileops.OperationConfig{})
	require.Error(t, err)
	require.Zero(t, calls)
	_, err = writeMetadataToFileInPlace(missing, map[string]any{"title": "x"}, fileops.OperationConfig{})
	require.ErrorIs(t, err, ErrTagsUnreadable)
	require.Zero(t, calls, "nothing can check what another writer did to a file TagLib cannot read")
	taglibAvailable = false
	_, err = writeMetadataToFileInPlace(missing, map[string]any{"title": "x"}, fileops.OperationConfig{})
	require.Error(t, err)
	require.Equal(t, 1, calls, "a build without TagLib uses the other writer")
}
