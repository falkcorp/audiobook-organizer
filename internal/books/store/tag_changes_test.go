// file: internal/books/store/tag_changes_test.go
// guid: 8a17ad03-6e69-4ace-97e5-3514d9385463

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMarkTagChanges_Genre(t *testing.T) {
	before := &Book{Genre: new("Fantasy")}
	for name, tc := range map[string]struct {
		genre  *string
		marked bool
	}{"changed": {new("Mystery"), true}, "cleared": {new(""), true}, "same": {new("Fantasy"), false}} {
		after := &Book{Genre: tc.genre}
		MarkTagChanges(before, after, false)
		require.Equal(t, tc.marked, after.MetadataUpdatedAt != nil, name)
	}
}
