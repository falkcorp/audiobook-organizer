// file: internal/books/store/fill_text_test.go
// guid: 2aaf7809-f6aa-4ac4-827b-d33d79218c11

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFillText(t *testing.T) {
	for name, tc := range map[string]struct {
		dst, src *string
		want     *string
		filled   bool
	}{
		"missing":            {nil, new("v"), new("v"), true},
		"empty":              {new(""), new("v"), new("v"), true},
		"spaces":             {new("  "), new("v"), new("v"), true},
		"has a value":        {new("mine"), new("v"), new("mine"), false},
		"nothing to give":    {new(""), nil, new(""), false},
		"only blank to give": {nil, new(" "), nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			dst := tc.dst
			require.Equal(t, tc.filled, FillText(&dst, tc.src))
			require.Equal(t, tc.want, dst)
		})
	}
}
