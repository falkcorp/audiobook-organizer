// file: internal/scanner/chapter_folder_shape_pin_test.go
// version: 1.0.0
// guid: c41e7a09-5b3d-4d82-a6f0-7e29b8d1530c
// last-edited: 2026-12-03

package scanner

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/chaptershape/folderrule"
)

// The folder rule lives in internal/chaptershape/folderrule and cannot import
// the scanner, so its file ceiling is a constant of its own. The scanner's row
// backstop (maxDirectoryBookFiles) and the rule's ceiling are one number; if
// they drift, a folder the rule accepts is refused by the backstop (or the
// reverse) and the folder is split again with no log line to say why.
func TestFolderRuleCeilingIsTheDirectoryBackstop(t *testing.T) {
	require.Equal(t, maxDirectoryBookFiles, folderrule.MaxFiles)
}
